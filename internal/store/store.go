// Package store keeps workpool's state in one SQLite file.
//
// All times are Unix milliseconds and 0 means "not yet".
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure Go driver, so binaries stay static

	"github.com/JoanathanPS/swindle/internal/secret"
)

// ErrNotFound is returned when a row does not exist, or is not visible to the caller.
var ErrNotFound = errors.New("not found")

// Store is safe for concurrent use.
type Store struct{ db *sql.DB }

// Now returns the current time in the store's unit.
func Now() int64 { return time.Now().UnixMilli() }

// Open creates or migrates the database at path.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	// The file holds queued prompts, so create it readable by the owner only.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	q := url.Values{"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(1)", "secure_delete(1)"},
		"_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection keeps writers from fighting each other. The load is tiny.
	db.SetMaxOpenConns(1)
	s := &Store{db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("database %s: %w", path, err)
	}
	return s, nil
}

// Close flushes and closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	return s.tx(func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		if v > len(migrations) {
			return fmt.Errorf("schema version %d is newer than this program understands (%d)", v, len(migrations))
		}
		for i := v; i < len(migrations); i++ {
			if _, err := tx.Exec(migrations[i]); err != nil {
				return fmt.Errorf("migration %d: %w", i+1, err)
			}
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", len(migrations)))
		return err
	})
}

func (s *Store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func one(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func query[T any](s *Store, scan func(*sql.Rows, *T) error, q string, args ...any) ([]T, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []T{}
	for rows.Next() {
		var v T
		if err := scan(rows, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Settings

// Setting returns "" when the key is not set.
func (s *Store) Setting(key string) (string, error) {
	var v string
	err := s.db.QueryRow("SELECT value FROM settings WHERE key=?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSetting stores or replaces a value.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec("INSERT INTO settings VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return err
}

// API keys

// APIKey is a client credential. The key itself is shown only once.
type APIKey struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
	RevokedAt  int64  `json:"revoked_at"`
}

// CreateAPIKey returns the plain key, which cannot be recovered later.
func (s *Store) CreateAPIKey(name string) (APIKey, string, error) {
	k := APIKey{ID: secret.ID("key_"), Name: name, CreatedAt: Now()}
	plain := secret.New(secret.APIKey)
	_, err := s.db.Exec("INSERT INTO api_keys(id,name,key_hash,created_at) VALUES(?,?,?,?)",
		k.ID, name, secret.Hash(plain), k.CreatedAt)
	return k, plain, err
}

// APIKeyByPlain finds a key that is still valid.
func (s *Store) APIKeyByPlain(plain string) (APIKey, error) {
	var k APIKey
	err := s.db.QueryRow("SELECT id,name,created_at,last_used_at,revoked_at FROM api_keys WHERE key_hash=? AND revoked_at=0",
		secret.Hash(plain)).Scan(&k.ID, &k.Name, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt)
	if err != nil {
		return k, notFound(err)
	}
	if now := Now(); now-k.LastUsedAt > 60_000 { // one write a minute is enough
		_, _ = s.db.Exec("UPDATE api_keys SET last_used_at=? WHERE id=?", now, k.ID)
	}
	return k, nil
}

// APIKeys lists every key, newest first.
func (s *Store) APIKeys() ([]APIKey, error) {
	return query(s, func(r *sql.Rows, k *APIKey) error {
		return r.Scan(&k.ID, &k.Name, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt)
	}, "SELECT id,name,created_at,last_used_at,revoked_at FROM api_keys ORDER BY created_at DESC")
}

// RevokeAPIKey takes effect on the next request.
func (s *Store) RevokeAPIKey(id string) error {
	return one(s.db.Exec("UPDATE api_keys SET revoked_at=? WHERE id=? AND revoked_at=0", Now(), id))
}

// Join tokens and workers

// CreateJoinToken returns a token that lets exactly one worker join.
func (s *Store) CreateJoinToken(ttl time.Duration) (string, error) {
	plain := secret.New(secret.JoinToken)
	now := Now()
	_, err := s.db.Exec("INSERT INTO worker_tokens(id,token_hash,created_at,expires_at) VALUES(?,?,?,?)",
		secret.ID("tok_"), secret.Hash(plain), now, now+ttl.Milliseconds())
	return plain, err
}

// Worker is a machine that has joined.
type Worker struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	CPUCores     int    `json:"cpu_cores"`
	TotalRAM     int64  `json:"total_ram"`
	AgentVersion string `json:"agent_version"`
	CreatedAt    int64  `json:"created_at"`
	LastSeenAt   int64  `json:"last_seen_at"`
	RevokedAt    int64  `json:"revoked_at"`
}

const workerCols = "id,name,os,arch,cpu_cores,total_ram,agent_version,created_at,last_seen_at,revoked_at"

func (w *Worker) fields() []any {
	return []any{&w.ID, &w.Name, &w.OS, &w.Arch, &w.CPUCores, &w.TotalRAM, &w.AgentVersion, &w.CreatedAt, &w.LastSeenAt, &w.RevokedAt}
}

// Join spends a token and creates a worker. It returns the plain credential.
func (s *Store) Join(token string, w Worker) (Worker, string, error) {
	w.ID, w.CreatedAt = secret.ID("wrk_"), Now()
	cred := secret.New(secret.WorkerCred)
	err := s.tx(func(tx *sql.Tx) error {
		if err := one(tx.Exec("UPDATE worker_tokens SET used_at=?, worker_id=? WHERE token_hash=? AND used_at=0 AND expires_at>?",
			w.CreatedAt, w.ID, secret.Hash(token), w.CreatedAt)); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO workers(id,name,credential_hash,os,arch,agent_version,created_at) VALUES(?,?,?,?,?,?,?)",
			w.ID, w.Name, secret.Hash(cred), w.OS, w.Arch, w.AgentVersion, w.CreatedAt)
		return err
	})
	return w, cred, err
}

// WorkerByCredential finds a worker that has not been revoked.
func (s *Store) WorkerByCredential(cred string) (Worker, error) {
	var w Worker
	err := s.db.QueryRow("SELECT "+workerCols+" FROM workers WHERE credential_hash=? AND revoked_at=0", secret.Hash(cred)).Scan(w.fields()...)
	return w, notFound(err)
}

// Workers lists every worker, including revoked ones.
func (s *Store) Workers() ([]Worker, error) {
	return query(s, func(r *sql.Rows, w *Worker) error { return r.Scan(w.fields()...) },
		"SELECT "+workerCols+" FROM workers ORDER BY created_at")
}

// SeenWorker records what a worker last reported.
func (s *Store) SeenWorker(w Worker) error {
	_, err := s.db.Exec("UPDATE workers SET os=?,arch=?,cpu_cores=?,total_ram=?,agent_version=?,last_seen_at=? WHERE id=?",
		w.OS, w.Arch, w.CPUCores, w.TotalRAM, w.AgentVersion, w.LastSeenAt, w.ID)
	return err
}

// RevokeWorker blocks a worker for good. It must join again with a new token.
func (s *Store) RevokeWorker(id string) error {
	return one(s.db.Exec("UPDATE workers SET revoked_at=? WHERE id=? AND revoked_at=0", Now(), id))
}

// Speed is what a worker achieved with a model, as a moving average.
type Speed struct {
	WorkerID  string  `json:"worker_id"`
	Model     string  `json:"model"`
	OutputTPS float64 `json:"output_tps"`
	PromptTPS float64 `json:"prompt_tps"`
	Samples   int     `json:"samples"`
}

// Speeds lists every measurement.
func (s *Store) Speeds() ([]Speed, error) {
	return query(s, func(r *sql.Rows, v *Speed) error {
		return r.Scan(&v.WorkerID, &v.Model, &v.OutputTPS, &v.PromptTPS, &v.Samples)
	}, "SELECT worker_id,model,output_tps,prompt_tps,samples FROM worker_models")
}

// SaveSpeed stores a measurement.
func (s *Store) SaveSpeed(v Speed) error {
	_, err := s.db.Exec(`INSERT INTO worker_models VALUES(?,?,?,?,?,?) ON CONFLICT(worker_id,model) DO UPDATE SET
		output_tps=excluded.output_tps, prompt_tps=excluded.prompt_tps, samples=excluded.samples, updated_at=excluded.updated_at`,
		v.WorkerID, v.Model, v.OutputTPS, v.PromptTPS, v.Samples, Now())
	return err
}

// Footprints returns the highest memory use seen per model.
func (s *Store) Footprints() (map[string]int64, error) {
	type row struct {
		m string
		b int64
	}
	rows, err := query(s, func(r *sql.Rows, v *row) error { return r.Scan(&v.m, &v.b) }, "SELECT model,peak_ram FROM model_footprints")
	out := map[string]int64{}
	for _, r := range rows {
		out[r.m] = r.b
	}
	return out, err
}

// SaveFootprint keeps the larger of the stored and the new value.
func (s *Store) SaveFootprint(model string, peak int64) error {
	_, err := s.db.Exec(`INSERT INTO model_footprints VALUES(?,?,?) ON CONFLICT(model) DO UPDATE SET
		peak_ram=max(peak_ram,excluded.peak_ram), updated_at=excluded.updated_at`, model, peak, Now())
	return err
}

// PolicyRow mirrors one line of the policy file, so the database shows what was in force.
type PolicyRow struct {
	Task, Model           string
	PassRate, MinPassRate float64
	CloudOnly             bool
}

// ReplacePolicies swaps in the policy that was just loaded.
func (s *Store) ReplacePolicies(rows []PolicyRow) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM task_policies"); err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := tx.Exec("INSERT INTO task_policies VALUES(?,?,?,?,?)", r.Task, r.Model, r.PassRate, r.MinPassRate, r.CloudOnly); err != nil {
				return err
			}
		}
		return nil
	})
}

// Cloud usage

// Usage is one provider's use on one day (UTC).
type Usage struct {
	Day      string `json:"day"`
	Provider string `json:"provider"`
	Requests int    `json:"requests"`
	Tokens   int    `json:"tokens"`
}

// ReserveCloud counts one request if the provider is still under its daily cap.
// Counting before the call means a crash can waste quota but never exceed it.
func (s *Store) ReserveCloud(day, provider string, limit int) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	err := one(s.db.Exec(`INSERT INTO cloud_usage(day,provider,requests) VALUES(?,?,1)
		ON CONFLICT(day,provider) DO UPDATE SET requests=requests+1 WHERE requests<?`, day, provider, limit))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// AddCloudTokens records tokens once a call has finished.
func (s *Store) AddCloudTokens(day, provider string, tokens int) error {
	_, err := s.db.Exec("UPDATE cloud_usage SET tokens=tokens+? WHERE day=? AND provider=?", tokens, day, provider)
	return err
}

// CloudUsage lists recent days, newest first.
func (s *Store) CloudUsage(limit int) ([]Usage, error) {
	return query(s, func(r *sql.Rows, u *Usage) error { return r.Scan(&u.Day, &u.Provider, &u.Requests, &u.Tokens) },
		"SELECT day,provider,requests,tokens FROM cloud_usage ORDER BY day DESC, provider LIMIT ?", limit)
}

// Jobs

// Job states.
const (
	Queued    = "queued"
	Running   = "running"
	Succeeded = "succeeded"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// Final reports whether a state can no longer change.
func Final(status string) bool {
	return status == Succeeded || status == Failed || status == Cancelled
}

// Job is one unit of work. Live jobs are stored without their content.
type Job struct {
	ID, APIKeyID     string
	Live             bool
	Kind, Task       string
	Model            string
	Request, Expect  string
	LocalOnly        bool
	QueueTimeoutMS   int64
	Status           string
	Result           string
	ErrorCode, Error string
	ServedModel      string
	ServedBy         string
	CreatedAt        int64
	StartedAt        int64
	FinishedAt       int64
}

const jobCols = `id,api_key_id,live,kind,task,model,request,expect,local_only,queue_timeout_ms,status,result,
	error_code,error,served_model,served_by,created_at,started_at,finished_at`

func (j *Job) fields() []any {
	return []any{&j.ID, &j.APIKeyID, &j.Live, &j.Kind, &j.Task, &j.Model, &j.Request, &j.Expect, &j.LocalOnly, &j.QueueTimeoutMS,
		&j.Status, &j.Result, &j.ErrorCode, &j.Error, &j.ServedModel, &j.ServedBy, &j.CreatedAt, &j.StartedAt, &j.FinishedAt}
}

// InsertJob adds a job.
func (s *Store) InsertJob(j Job) error {
	_, err := s.db.Exec("INSERT INTO jobs("+jobCols+") VALUES(?"+strings.Repeat(",?", 18)+")", j.fields()...)
	return err
}

// UpdateJob writes everything that changes during a job's life. A finished job is
// never changed again, which is what makes late duplicate results harmless.
func (s *Store) UpdateJob(j Job) error {
	return one(s.db.Exec(`UPDATE jobs SET request=?,status=?,result=?,error_code=?,error=?,served_model=?,served_by=?,started_at=?,finished_at=?
		WHERE id=? AND status IN ('queued','running')`,
		j.Request, j.Status, j.Result, j.ErrorCode, j.Error, j.ServedModel, j.ServedBy, j.StartedAt, j.FinishedAt, j.ID))
}

// JobByID returns a job if it belongs to the key. An empty key means the admin.
func (s *Store) JobByID(id, apiKeyID string) (Job, error) {
	var j Job
	err := s.db.QueryRow("SELECT "+jobCols+" FROM jobs WHERE id=? AND (?='' OR api_key_id=?)", id, apiKeyID, apiKeyID).Scan(j.fields()...)
	return j, notFound(err)
}

// JobFilter narrows Jobs. Empty fields match everything.
type JobFilter struct {
	APIKeyID, Status string
	AsyncOnly        bool
	Limit            int
}

// Jobs lists jobs without their content, newest first.
func (s *Store) Jobs(f JobFilter) ([]Job, error) {
	cols := strings.NewReplacer("request,expect", "'','{}'", "result,", "'',").Replace(jobCols)
	return query(s, func(r *sql.Rows, j *Job) error { return r.Scan(j.fields()...) },
		"SELECT "+cols+` FROM jobs WHERE (?1='' OR api_key_id=?1) AND (?2='' OR status=?2) AND (?3=0 OR live=0)
		ORDER BY created_at DESC, rowid DESC LIMIT ?4`, f.APIKeyID, f.Status, f.AsyncOnly, f.Limit)
}

// Attempt is one try at a job on one worker or cloud provider.
type Attempt struct {
	ID           string `json:"id"`
	JobID        string `json:"job_id"`
	WorkerID     string `json:"worker_id,omitempty"`
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model"`
	Status       string `json:"status"`
	ErrorCode    string `json:"error_code,omitempty"`
	Error        string `json:"error,omitempty"`
	Counted      bool   `json:"counted"`
	StartedAt    int64  `json:"started_at_ms"`
	FinishedAt   int64  `json:"finished_at_ms,omitempty"`
	TotalMS      int64  `json:"total_ms,omitempty"`
	TTFTMS       int64  `json:"ttft_ms,omitempty"`
	PromptTokens int    `json:"prompt_tokens,omitempty"`
	OutputTokens int    `json:"output_tokens,omitempty"`
	PeakRAM      int64  `json:"peak_ram,omitempty"`
}

const attemptCols = `id,job_id,worker_id,provider,model,status,error_code,error,counted,started_at,finished_at,
	total_ms,ttft_ms,prompt_tokens,output_tokens,peak_ram`

func (a *Attempt) fields() []any {
	return []any{&a.ID, &a.JobID, &a.WorkerID, &a.Provider, &a.Model, &a.Status, &a.ErrorCode, &a.Error, &a.Counted, &a.StartedAt,
		&a.FinishedAt, &a.TotalMS, &a.TTFTMS, &a.PromptTokens, &a.OutputTokens, &a.PeakRAM}
}

// SaveAttempt inserts or replaces an attempt.
func (s *Store) SaveAttempt(a Attempt) error {
	_, err := s.db.Exec("INSERT OR REPLACE INTO job_attempts("+attemptCols+") VALUES(?"+strings.Repeat(",?", 15)+")", a.fields()...)
	return err
}

// Attempts lists the attempts of a job in order.
func (s *Store) Attempts(jobID string) ([]Attempt, error) {
	return query(s, func(r *sql.Rows, a *Attempt) error { return r.Scan(a.fields()...) },
		"SELECT "+attemptCols+" FROM job_attempts WHERE job_id=? ORDER BY started_at, rowid", jobID)
}

// WorkerStats sums up a worker's history.
type WorkerStats struct {
	WorkerID     string  `json:"worker_id"`
	Succeeded    int     `json:"succeeded"`
	Failed       int     `json:"failed"`
	OutputTokens int64   `json:"output_tokens"`
	AvgMS        float64 `json:"avg_ms"`
}

// StatsByWorker returns totals keyed by worker ID.
func (s *Store) StatsByWorker() (map[string]WorkerStats, error) {
	rows, err := query(s, func(r *sql.Rows, w *WorkerStats) error {
		return r.Scan(&w.WorkerID, &w.Succeeded, &w.Failed, &w.OutputTokens, &w.AvgMS)
	}, `SELECT worker_id, sum(status='succeeded'), sum(status='failed'), sum(output_tokens),
		coalesce(avg(CASE WHEN status='succeeded' THEN total_ms END),0)
		FROM job_attempts WHERE worker_id<>'' GROUP BY worker_id`)
	out := map[string]WorkerStats{}
	for _, r := range rows {
		out[r.WorkerID] = r
	}
	return out, err
}

// JobCounts counts jobs by state.
func (s *Store) JobCounts() (map[string]int, error) {
	type row struct {
		k string
		n int
	}
	rows, err := query(s, func(r *sql.Rows, v *row) error { return r.Scan(&v.k, &v.n) }, "SELECT status,count(*) FROM jobs GROUP BY status")
	out := map[string]int{}
	for _, r := range rows {
		out[r.k] = r.n
	}
	return out, err
}

// Recover prepares the queue after a restart. Attempts that were running cannot be
// continued and do not count against the job. Live requests lost their client, so
// they fail. The remaining async jobs are returned oldest first.
func (s *Store) Recover() ([]Job, error) {
	now := Now()
	const msg = "the coordinator restarted"
	err := s.tx(func(tx *sql.Tx) error {
		for _, q := range []string{
			"UPDATE job_attempts SET status='failed', error_code='restart', error=?, counted=0, finished_at=? WHERE status='running'",
			"UPDATE jobs SET status='failed', error_code='restart', error=?, finished_at=? WHERE live=1 AND status IN ('queued','running')",
		} {
			if _, err := tx.Exec(q, msg, now); err != nil {
				return err
			}
		}
		_, err := tx.Exec("UPDATE jobs SET status='queued' WHERE status='running'")
		return err
	})
	if err != nil {
		return nil, err
	}
	return query(s, func(r *sql.Rows, j *Job) error { return r.Scan(j.fields()...) },
		"SELECT "+jobCols+" FROM jobs WHERE status='queued' ORDER BY created_at, rowid")
}

// ExpireResults blanks the output of jobs that finished before the cutoff. The
// job's metadata stays, so statistics are not affected.
func (s *Store) ExpireResults(before int64) (int64, error) {
	res, err := s.db.Exec("UPDATE jobs SET result='', expect='' WHERE finished_at>0 AND finished_at<? AND (result<>'' OR expect<>'')", before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
