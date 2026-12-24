package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/JoanathanPS/swindle/internal/cloud"
	"github.com/JoanathanPS/swindle/internal/openai"
	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/scheduler"
	"github.com/JoanathanPS/swindle/internal/secret"
	"github.com/JoanathanPS/swindle/internal/store"
	"github.com/JoanathanPS/swindle/internal/validate"
)

// Error codes a job can end with, next to those an agent reports.
const (
	codeNoCapacity   = "no_capacity"
	codeQueueExpired = "queue_expired"
	codeWorkerLost   = "worker_lost"
	codeLeaseExpired = "lease_expired"
	codeInvalid      = "invalid_output"
	codeCloud        = "cloud_error"
	codeCancelled    = "cancelled"
	codeInterrupted  = "stream_interrupted"
	codeInternal     = "internal_error"
)

const (
	maxOutputBytes    = 32 << 20
	maxCloudAttempts  = 4
	defaultCloudPause = time.Minute
)

var errQueueFull = errors.New("the queue is full")

type job struct {
	store.Job
	req    *openai.Request
	expect *validate.Expect
	task   policy.Task
	// want is the canonical local model, or "" for any allowed one.
	want string
	// provider is set when the client named a cloud model.
	provider string
	sink     *sink
	stream   bool

	localAttempts int
	cloudAttempts int
	cloudFailed   map[string]bool
	failedOn      map[string]bool
	lastError     string
	waiting       string // why it is still queued
	deadline      time.Time
	active        *attempt
}

type attempt struct {
	store.Attempt
	job       *job
	worker    *workerConn
	provider  *cloud.Provider
	cancel    context.CancelFunc
	leaseLen  time.Duration
	lease     time.Time
	footprint int64
	asm       openai.Assembler
	pending   []json.RawMessage // chunks held back until there is real output
	sent      bool              // the client has seen output
	bytes     int
	day       string
}

type health struct {
	fails int
	until time.Time
}

type speed struct {
	scheduler.Speed
	samples int
}

// Dispatcher owns all queue state. One mutex guards everything, because each step
// is short and the number of machines is small.
type Dispatcher struct {
	cfg      Config
	store    *store.Store
	policy   *policy.File
	cloud    []*cloud.Provider
	log      *slog.Logger
	metrics  *metrics
	seeds    map[string]policy.Footprint
	stopped  context.Context
	cloudRun sync.WaitGroup

	mu         sync.Mutex
	workers    map[string]*workerConn
	jobs       map[string]*job // queued or running
	queue      []*job          // queued only, in serving order
	attempts   map[string]*attempt
	health     map[string]*health
	speeds     map[string]map[string]speed
	peaks      map[string]int64
	cloudPause map[string]time.Time
}

func newDispatcher(ctx context.Context, cfg Config, st *store.Store, pol *policy.File, providers []*cloud.Provider, log *slog.Logger) (*Dispatcher, error) {
	d := &Dispatcher{cfg: cfg, store: st, policy: pol, cloud: providers, log: log, metrics: newMetrics(), stopped: ctx,
		seeds: map[string]policy.Footprint{}, workers: map[string]*workerConn{}, jobs: map[string]*job{}, attempts: map[string]*attempt{},
		health: map[string]*health{}, speeds: map[string]map[string]speed{}, cloudPause: map[string]time.Time{}}
	for m, f := range pol.Models {
		d.seeds[policy.Canonical(m)] = f
	}
	var rows []store.PolicyRow
	for name, t := range pol.Tasks {
		if t.CloudOnly {
			rows = append(rows, store.PolicyRow{Task: name, CloudOnly: true})
		}
		for m, r := range t.Models {
			rows = append(rows, store.PolicyRow{Task: name, Model: m, PassRate: r, MinPassRate: t.MinPassRate})
		}
	}
	if err := st.ReplacePolicies(rows); err != nil {
		return nil, err
	}
	var err error
	if d.peaks, err = st.Footprints(); err != nil {
		return nil, err
	}
	speeds, err := st.Speeds()
	if err != nil {
		return nil, err
	}
	for _, s := range speeds {
		d.setSpeed(s.WorkerID, s.Model, speed{scheduler.Speed{Output: s.OutputTPS, Prompt: s.PromptTPS}, s.Samples})
	}
	return d, d.recover()
}

func (d *Dispatcher) setSpeed(worker, model string, s speed) {
	if d.speeds[worker] == nil {
		d.speeds[worker] = map[string]speed{}
	}
	d.speeds[worker][model] = s
}

func (d *Dispatcher) recover() error {
	rows, err := d.store.Recover()
	if err != nil {
		return err
	}
	for _, r := range rows {
		j, err := d.prepare(r, []byte(r.Request), json.RawMessage(r.Expect))
		if err != nil {
			// The policy file changed while the job was waiting.
			r.Status, r.ErrorCode, r.Error, r.FinishedAt, r.Request = store.Failed, protocol.ErrRequest, err.Error(), store.Now(), ""
			if err := d.store.UpdateJob(r); err != nil {
				return err
			}
			continue
		}
		past, err := d.store.Attempts(r.ID)
		if err != nil {
			return err
		}
		for _, a := range past {
			if !a.Counted {
				continue
			}
			if a.WorkerID != "" {
				j.localAttempts++
				j.failedOn[a.WorkerID] = true
			} else {
				j.cloudAttempts++
			}
			j.lastError = a.Error
		}
		d.jobs[j.ID] = j
		d.queue = append(d.queue, j)
	}
	if len(d.queue) > 0 {
		d.log.Info("restored queued jobs", "count", len(d.queue))
	}
	return nil
}

// requestError is a mistake in the request that no retry can fix.
type requestError struct{ code, msg string }

func (e *requestError) Error() string { return e.msg }

func bad(code, format string, a ...any) error { return &requestError{code, fmt.Sprintf(format, a...)} }

// prepare checks a request and works out which models may serve it.
func (d *Dispatcher) prepare(r store.Job, body []byte, expect json.RawMessage) (*job, error) {
	j := &job{Job: r, cloudFailed: map[string]bool{}, failedOn: map[string]bool{}}
	var err error
	switch r.Kind {
	case protocol.KindChat:
		j.req, err = openai.ParseChat(body)
	case protocol.KindEmbed:
		j.req, err = openai.ParseEmbeddings(body)
		j.Task = policy.Embed
	default:
		return nil, bad(protocol.ErrRequest, `type must be "chat" or "embeddings"`)
	}
	if err != nil {
		return nil, bad(protocol.ErrRequest, "%s", err)
	}
	if j.Task == "" {
		j.Task = policy.Other
	}
	var ok bool
	if j.task, ok = d.policy.Tasks[j.Task]; !ok {
		return nil, bad("unknown_task", "unknown task %q; known tasks: %s", j.Task, strings.Join(d.policy.TaskNames(), ", "))
	}
	if len(expect) > 0 && string(expect) != "null" {
		if err := json.Unmarshal(expect, &j.expect); err != nil {
			return nil, bad(protocol.ErrRequest, "expect: %s", err)
		}
		if err := j.expect.Check(); err != nil {
			return nil, bad(protocol.ErrRequest, "%s", err)
		}
		if r.Kind == protocol.KindEmbed {
			return nil, bad(protocol.ErrRequest, "expect only applies to chat jobs")
		}
	}

	model := j.req.Model
	if model == "" || model == "auto" {
		j.Model = "auto"
		if r.Kind == protocol.KindEmbed {
			// Vectors from different models cannot be compared, so "auto" is always the same one.
			names := j.task.Names()
			if len(names) == 0 {
				return nil, bad("model_required", "name an embedding model; the policy lists none")
			}
			j.want, j.Model = names[0], names[0]
		}
		return j, nil
	}
	for _, p := range d.cloud {
		if model == p.ID() || model == p.Name {
			if r.Kind == protocol.KindEmbed || j.task.NoCloud {
				return nil, bad("model_not_allowed", "task %q never uses the cloud", j.Task)
			}
			if r.LocalOnly {
				return nil, bad("model_not_allowed", "%s is a cloud model, but the request is local-only", model)
			}
			j.provider, j.Model = p.Name, p.ID()
			return j, nil
		}
	}
	j.want = policy.Canonical(model)
	j.Model = j.want
	if j.task.CloudOnly {
		return nil, bad("model_not_allowed", `no local model passed the tests for task %q; use model "auto" to send it to the cloud`, j.Task)
	}
	if _, ok := j.task.PassRate(j.want); !ok {
		return nil, bad("model_not_allowed", `model %q is not allowed for task %q; allowed: %s. Use "auto" to let workpool choose`,
			model, j.Task, strings.Join(append(j.task.Names(), "auto"), ", "))
	}
	return j, nil
}

// submit stores a job and tries to start it at once.
func (d *Dispatcher) submit(j *job) error {
	j.ID, j.Status, j.CreatedAt = secret.ID("job_"), store.Queued, store.Now()
	j.deadline = time.Now().Add(d.cfg.LiveWait)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.queue) >= d.cfg.MaxQueued {
		return errQueueFull
	}
	if err := d.store.InsertJob(j.Job); err != nil {
		return err
	}
	d.jobs[j.ID] = j
	d.enqueue(j)
	d.pump(time.Now())
	return nil
}

// enqueue keeps live jobs first and the oldest first within each group.
func (d *Dispatcher) enqueue(j *job) {
	at := sort.Search(len(d.queue), func(i int) bool {
		q := d.queue[i]
		if q.Live != j.Live {
			return j.Live
		}
		return q.CreatedAt > j.CreatedAt
	})
	d.queue = slices.Insert(d.queue, at, j)
	j.Status = store.Queued
}

// pump places as many queued jobs as possible. The mutex must be held.
func (d *Dispatcher) pump(now time.Time) {
	for _, j := range slices.Clone(d.queue) {
		if j.Status == store.Queued {
			d.place(j, now)
		}
	}
}

func (d *Dispatcher) params() scheduler.Params {
	return scheduler.Params{Margin: d.cfg.RAMMargin, LoadedFloor: d.cfg.LoadedFloor, HeartbeatMax: d.cfg.HeartbeatMax,
		AllowPull: d.cfg.AllowPull, Peaks: d.peaks, Seeds: d.seeds}
}

func (d *Dispatcher) snapshot() []scheduler.Worker {
	out := make([]scheduler.Worker, 0, len(d.workers))
	for _, w := range d.workers {
		if w.closing {
			continue
		}
		s := scheduler.Worker{ID: w.id, Name: w.name, LastHeartbeat: w.seen, OllamaUp: w.hb.OllamaUp, Models: w.hb.Models, FreeRAM: w.hb.FreeRAM,
			Running: max(len(w.attempts), w.hb.Running), Max: max(w.hb.MaxConcurrency, 1), AllowPull: w.hb.AllowPull, Speeds: map[string]scheduler.Speed{}}
		for _, a := range w.attempts {
			s.Reserved += a.footprint
		}
		for m, v := range d.speeds[w.id] {
			s.Speeds[m] = v.Speed
		}
		if h := d.health[w.id]; h != nil {
			s.CooldownUntil = h.until
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

type cloudState int

const (
	cloudStarted cloudState = iota
	cloudPaused             // rate limited: works again in a minute or so
	cloudQuota              // daily cap reached: works again tomorrow
	cloudNever
)

// place starts a queued job, leaves it queued, or fails it.
func (d *Dispatcher) place(j *job, now time.Time) {
	exhausted := j.localAttempts >= d.cfg.MaxLocalAttempts
	want := j.want
	if exhausted || j.provider != "" || j.task.CloudOnly {
		state, why := d.startCloud(j, now)
		switch {
		case state == cloudStarted:
			return
		case !j.Live && (state == cloudPaused || state == cloudQuota && !exhausted):
			j.waiting = why
			d.expire(j, now)
			return
		case exhausted:
			d.finish(j, store.Failed, d.lastCode(j), fmt.Sprintf("%d local attempts failed, last error: %s; %s", j.localAttempts, j.lastError, why), nil)
			return
		case j.task.CloudOnly:
			d.finish(j, store.Failed, codeNoCapacity, fmt.Sprintf("no local model passed the tests for task %q; %s", j.Task, why), nil)
			return
		}
		want = "" // the named cloud model is not available: any allowed local model may answer
	}

	dec := scheduler.Pick(scheduler.Job{Kind: j.Kind, Task: j.task, Model: want, PromptTokens: j.req.PromptTokens,
		OutputTokens: j.outputTokens(), FailedOn: j.failedOn}, d.snapshot(), now, d.params())
	if dec.Best != nil {
		d.assign(j, dec.Best, now)
		return
	}
	reasons := strings.Join(dec.Reasons, "; ")
	j.waiting = reasons
	if j.Live {
		state, why := d.startCloud(j, now)
		if state == cloudStarted || (dec.Waiting && now.Before(j.deadline)) {
			return
		}
		d.finish(j, store.Failed, codeNoCapacity, fmt.Sprintf("no worker can take this request (%s); %s", reasons, why), nil)
		return
	}
	waited := now.Sub(time.UnixMilli(j.CreatedAt))
	if waited >= time.Duration(j.QueueTimeoutMS)*time.Millisecond {
		if state, _ := d.startCloud(j, now); state == cloudStarted {
			return
		}
	}
	d.expire(j, now)
}

func (d *Dispatcher) lastCode(j *job) string {
	if a, err := d.store.Attempts(j.ID); err == nil && len(a) > 0 && a[len(a)-1].ErrorCode != "" {
		return a[len(a)-1].ErrorCode
	}
	return protocol.ErrOllama
}

func (d *Dispatcher) expire(j *job, now time.Time) {
	if now.Sub(time.UnixMilli(j.CreatedAt)) >= d.cfg.MaxQueueTime {
		d.finish(j, store.Failed, codeQueueExpired, "no worker could take the job in time: "+j.waiting, nil)
	}
}

func (j *job) outputTokens() int {
	n := j.task.OutputTokens
	if n == 0 {
		n = 200
	}
	if j.req.MaxTokens > 0 {
		n = min(n, j.req.MaxTokens)
	}
	return n
}

func (d *Dispatcher) begin(j *job, a *attempt, now time.Time) {
	a.ID, a.JobID, a.Status, a.Counted, a.StartedAt = secret.ID("att_"), j.ID, store.Running, true, now.UnixMilli()
	a.job, j.active, j.waiting = j, a, ""
	d.queue = slices.DeleteFunc(d.queue, func(q *job) bool { return q == j })
	d.attempts[a.ID] = a
	j.Status = store.Running
	if j.StartedAt == 0 {
		j.StartedAt = a.StartedAt
	}
	d.save(d.store.SaveAttempt(a.Attempt))
	d.save(d.store.UpdateJob(j.Job))
}

func (d *Dispatcher) save(err error) {
	if err != nil {
		d.log.Error("database write failed", "error", err)
	}
}

func (d *Dispatcher) assign(j *job, c *scheduler.Choice, now time.Time) {
	var body json.RawMessage
	var err error
	if j.Kind == protocol.KindChat {
		extra := map[string]any{}
		if j.expect != nil && len(j.expect.Schema) > 0 && !j.req.Has("response_format") {
			// Ollama can force the output into this shape, which saves retries.
			extra["response_format"] = map[string]any{"type": "json_schema",
				"json_schema": map[string]any{"name": "output", "schema": j.expect.Schema}}
		}
		body, err = j.req.ChatBody(c.Model, extra)
	} else {
		body, err = j.req.Body(map[string]any{"model": c.Model})
	}
	if err != nil {
		d.finish(j, store.Failed, codeInternal, err.Error(), nil)
		return
	}
	w := d.workers[c.WorkerID]
	timeout := d.cfg.JobTimeout
	if c.Pull {
		timeout *= 4
	}
	a := &attempt{Attempt: store.Attempt{WorkerID: w.id, Model: c.Model}, worker: w, footprint: c.Footprint,
		leaseLen: max(d.cfg.MinLease, time.Duration(float64(c.Expected)*d.cfg.LeaseFactor))}
	a.lease = now.Add(a.leaseLen)
	d.begin(j, a, now)
	w.attempts[a.ID] = a
	d.log.Info("job assigned", "job", j.ID, "attempt", a.ID, "worker", w.name, "model", c.Model, "task", j.Task,
		"expected_s", c.Expected.Seconds(), "lease_s", a.leaseLen.Seconds())
	if !w.post(protocol.Message{Type: protocol.TypeAssign, Assign: &protocol.Assign{AttemptID: a.ID, JobID: j.ID, Kind: j.Kind,
		Model: c.Model, Request: body, Unload: c.Unload, Pull: c.Pull, TimeoutMS: timeout.Milliseconds()}}) {
		w.close("the worker does not read its messages")
	}
}

// startCloud tries each usable provider once.
func (d *Dispatcher) startCloud(j *job, now time.Time) (cloudState, string) {
	switch {
	case len(d.cloud) == 0:
		return cloudNever, "cloud overflow is off"
	case j.Kind != protocol.KindChat || j.task.NoCloud:
		return cloudNever, "this task never uses the cloud"
	case j.LocalOnly:
		return cloudNever, "the request is local-only"
	case j.cloudAttempts >= maxCloudAttempts:
		return cloudNever, "the cloud failed too: " + j.lastError
	}
	state := cloudNever
	var why []string
	day := now.UTC().Format(time.DateOnly)
	for _, p := range d.cloud {
		if j.provider != "" && p.Name != j.provider {
			continue
		}
		if j.cloudFailed[p.Name] {
			why = append(why, p.Name+" already failed")
			continue
		}
		if until := d.cloudPause[p.Name]; now.Before(until) {
			why = append(why, p.Name+" is rate limited")
			state = cloudPaused
			continue
		}
		body, err := p.Body(j.req)
		if err != nil {
			why = append(why, err.Error())
			continue
		}
		ok, err := d.store.ReserveCloud(day, p.Name, p.DailyLimit)
		if err != nil {
			d.save(err)
			continue
		}
		if !ok {
			why = append(why, fmt.Sprintf("%s daily limit of %d requests is used up", p.Name, p.DailyLimit))
			state = min(state, cloudQuota)
			continue
		}
		ctx, cancel := context.WithTimeout(d.stopped, d.cfg.JobTimeout)
		a := &attempt{Attempt: store.Attempt{Provider: p.Name, Model: p.ID()}, provider: p, cancel: cancel, day: day}
		d.begin(j, a, now)
		d.log.Info("job sent to the cloud", "job", j.ID, "attempt", a.ID, "provider", p.Name, "task", j.Task)
		d.cloudRun.Go(func() { d.runCloud(ctx, a, body) })
		return cloudStarted, ""
	}
	return state, "cloud: " + strings.Join(why, ", ")
}

func (d *Dispatcher) runCloud(ctx context.Context, a *attempt, body json.RawMessage) {
	defer a.cancel()
	start := time.Now()
	var ttft int64
	err := a.provider.Chat(ctx, body, func(c json.RawMessage) error {
		if ttft == 0 {
			ttft = max(time.Since(start).Milliseconds(), 1)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.attempts[a.ID] != a {
			return context.Canceled
		}
		_, err := d.consume(a, c)
		return err
	})
	if d.stopped.Err() != nil {
		return // shutting down; the attempt is recovered at the next start
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.attempts[a.ID] != a {
		return
	}
	a.TotalMS, a.TTFTMS = time.Since(start).Milliseconds(), ttft
	u := a.asm.Usage()
	a.PromptTokens, a.OutputTokens = u.PromptTokens, u.CompletionTokens
	d.save(d.store.AddCloudTokens(a.day, a.Provider, u.TotalTokens))
	now := time.Now()
	if err == nil {
		d.complete(a, nil)
	} else {
		var ce *cloud.Error
		limited := errors.As(err, &ce) && ce.RateLimited()
		if limited {
			pause := max(ce.RetryAfter, defaultCloudPause)
			d.cloudPause[a.Provider] = now.Add(pause)
			d.log.Warn("cloud provider is rate limiting", "provider", a.Provider, "pause_s", pause.Seconds())
		}
		if !limited || a.job.Live {
			a.job.cloudFailed[a.Provider] = true
		}
		d.failAttempt(a, codeCloud, err.Error(), true)
	}
	d.pump(now)
}

// consume adds one stream chunk to an attempt and forwards it to a streaming client.
func (d *Dispatcher) consume(a *attempt, c json.RawMessage) (openai.Info, error) {
	if a.bytes += len(c); a.bytes > maxOutputBytes {
		return openai.Info{}, errors.New("the output is too large")
	}
	info, err := a.asm.Add(c)
	if err != nil {
		return info, err
	}
	if a.job.stream {
		// Hold everything back until real output arrives, so that a worker dying
		// before that can be replaced without the client noticing.
		a.pending = append(a.pending, c)
		if info.Output || a.sent {
			a.sent = true
			a.job.sink.push(a.Model, d.servedBy(a), a.pending...)
			a.pending = nil
		}
	}
	return info, nil
}

func (d *Dispatcher) servedBy(a *attempt) string {
	if a.worker != nil {
		return a.worker.name
	}
	return a.Provider
}

// progress handles a worker's progress message and renews the lease.
func (d *Dispatcher) progress(w *workerConn, p protocol.Progress) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := w.attempts[p.AttemptID]
	if a == nil {
		return // an attempt we gave up on
	}
	a.lease = time.Now().Add(a.leaseLen)
	for _, c := range p.Chunks {
		if _, err := d.consume(a, c); err != nil {
			d.failAttempt(a, protocol.ErrOllama, err.Error(), true)
			d.pump(time.Now())
			return
		}
	}
}

// result handles a worker's final message. Only the running attempt counts, so a
// late or repeated result changes nothing.
func (d *Dispatcher) result(w *workerConn, r protocol.Result) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := w.attempts[r.AttemptID]
	if a == nil {
		d.metrics.lateResults++
		d.log.Info("ignored a late result", "attempt", r.AttemptID, "worker", w.name)
		return
	}
	t := r.Timing
	a.TotalMS, a.TTFTMS, a.PromptTokens, a.OutputTokens, a.PeakRAM = t.TotalMS, t.TTFTMS, t.PromptTokens, t.OutputTokens, t.PeakRAM
	if r.OK {
		d.learn(w, a, t)
		d.complete(a, r.Output)
	} else {
		// "busy" means the assignment crossed another one; that is nobody's failure.
		d.failAttempt(a, r.ErrorCode, r.Error, r.ErrorCode != protocol.ErrBusy)
	}
	d.pump(time.Now())
}

const maxSamples = 1 << 30

// learn updates the speed and RAM figures the scheduler uses.
func (d *Dispatcher) learn(w *workerConn, a *attempt, t protocol.Timing) {
	name := policy.Canonical(a.Model)
	s := d.speeds[w.id][name]
	blend := func(old, sample float64) float64 {
		if old == 0 {
			return sample
		}
		return old*0.7 + sample*0.3
	}
	if a.job.Kind == protocol.KindEmbed {
		if t.TotalMS > 0 && t.PromptTokens > 0 && t.WasLoaded {
			s.Prompt = blend(s.Prompt, float64(t.PromptTokens)*1000/float64(t.TotalMS))
		}
	} else {
		// Very short answers say little about speed.
		if gen := t.TotalMS - t.TTFTMS; t.OutputTokens >= 8 && t.TTFTMS > 0 && gen > 0 {
			s.Output = blend(s.Output, float64(t.OutputTokens-1)*1000/float64(gen))
		}
		if t.WasLoaded && t.PromptTokens >= 32 && t.TTFTMS > 0 {
			s.Prompt = blend(s.Prompt, float64(t.PromptTokens)*1000/float64(t.TTFTMS))
		}
	}
	s.samples = min(s.samples+1, maxSamples)
	d.setSpeed(w.id, name, s)
	d.save(d.store.SaveSpeed(store.Speed{WorkerID: w.id, Model: name, OutputTPS: s.Output, PromptTPS: s.Prompt, Samples: s.samples}))
	if t.PeakRAM > d.peaks[name] {
		d.peaks[name] = t.PeakRAM
		d.save(d.store.SaveFootprint(name, t.PeakRAM))
	}
}

// complete checks the output of an attempt and finishes the job, or retries it.
func (d *Dispatcher) complete(a *attempt, output json.RawMessage) {
	j := a.job
	if a.worker != nil {
		delete(d.health, a.worker.id)
	}
	if j.Kind == protocol.KindEmbed {
		var v struct {
			Data []struct {
				Embedding json.RawMessage `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(output, &v); err != nil || len(v.Data) == 0 || len(v.Data[0].Embedding) == 0 {
			d.failAttempt(a, codeInvalid, "the worker returned no embeddings", true)
			return
		}
	} else {
		if !a.asm.Finished() {
			d.failAttempt(a, protocol.ErrOllama, "the answer is incomplete", true)
			return
		}
		if !j.Live && (j.expect != nil || !a.asm.HasToolCalls()) {
			text, err := j.expect.Output(a.asm.Text())
			if err != nil {
				d.failAttempt(a, codeInvalid, err.Error(), true)
				return
			}
			a.asm.SetText(text)
		}
		output = a.asm.Response()
	}
	d.endAttempt(a, store.Succeeded, "", "")
	j.ServedModel, j.ServedBy = a.Model, d.servedBy(a)
	d.finish(j, store.Succeeded, "", "", output)
}

func (d *Dispatcher) endAttempt(a *attempt, status, code, msg string) {
	a.Status, a.ErrorCode, a.Error, a.FinishedAt = status, code, msg, store.Now()
	delete(d.attempts, a.ID)
	if a.worker != nil {
		delete(a.worker.attempts, a.ID)
	}
	a.job.active = nil
	d.save(d.store.SaveAttempt(a.Attempt))
	d.metrics.attempt(a, code)
}

// failAttempt ends an attempt and puts its job back in the queue, unless a retry is
// useless or would repeat text the client has already seen.
func (d *Dispatcher) failAttempt(a *attempt, code, msg string, counted bool) {
	j := a.job
	a.Counted = counted
	d.endAttempt(a, store.Failed, code, msg)
	d.log.Warn("attempt failed", "job", j.ID, "attempt", a.ID, "on", d.servedBy(a), "code", code, "error", msg)
	if a.worker != nil {
		// Harmless if the worker already stopped by itself.
		a.worker.post(protocol.Message{Type: protocol.TypeCancel, Cancel: &protocol.Cancel{AttemptID: a.ID}})
	}
	j.lastError = msg
	if counted && a.worker != nil {
		j.localAttempts++
		j.failedOn[a.worker.id] = true
		if code != codeInvalid && code != codeWorkerLost && code != protocol.ErrRequest && code != protocol.ErrCancelled {
			d.penalise(a.worker)
		}
	}
	if counted && a.worker == nil {
		j.cloudAttempts++
	}
	switch {
	case a.sent:
		d.finish(j, store.Failed, codeInterrupted, "the answer was cut off: "+msg, nil)
	case code == protocol.ErrRequest:
		d.finish(j, store.Failed, code, msg, nil)
	default:
		j.deadline = time.Now().Add(d.cfg.LiveWait)
		d.enqueue(j)
		d.save(d.store.UpdateJob(j.Job))
	}
}

// penalise pauses a worker that keeps failing, so it cannot burn through the queue.
func (d *Dispatcher) penalise(w *workerConn) {
	h := d.health[w.id]
	if h == nil {
		h = &health{}
		d.health[w.id] = h
	}
	h.fails++
	pause := min(d.cfg.Cooldown<<min(h.fails-1, 10), d.cfg.MaxCooldown)
	h.until = time.Now().Add(pause)
	d.log.Warn("worker paused after an error", "worker", w.name, "errors_in_a_row", h.fails, "pause_s", pause.Seconds())
}

// finish moves a job to its final state.
func (d *Dispatcher) finish(j *job, status, code, msg string, output json.RawMessage) {
	d.queue = slices.DeleteFunc(d.queue, func(q *job) bool { return q == j })
	delete(d.jobs, j.ID)
	j.Status, j.ErrorCode, j.Error, j.FinishedAt = status, code, msg, store.Now()
	j.Request = "" // the prompt is no longer needed
	if !j.Live {
		j.Result = string(output)
	}
	d.save(d.store.UpdateJob(j.Job))
	d.metrics.job(j)
	d.log.Info("job finished", "job", j.ID, "task", j.Task, "status", status, "code", code, "served_by", j.ServedBy, "model", j.ServedModel,
		"total_s", float64(j.FinishedAt-j.CreatedAt)/1000)
	if d.cfg.LogContent {
		prompt, _ := j.req.Body(nil)
		d.log.Debug("job content", "job", j.ID, "request", string(prompt), "output", string(output))
	}
	if j.sink != nil {
		j.sink.finish(outcome{OK: status == store.Succeeded, Response: output, Code: code, Message: msg, Model: j.ServedModel, ServedBy: j.ServedBy})
	}
}

// cancelJob stops a job. It reports false if the job is not queued or running.
func (d *Dispatcher) cancelJob(id, reason string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.jobs[id]
	if j == nil {
		return false
	}
	if a := j.active; a != nil {
		a.Counted = false
		d.endAttempt(a, store.Cancelled, codeCancelled, reason)
		if a.worker != nil {
			a.worker.post(protocol.Message{Type: protocol.TypeCancel, Cancel: &protocol.Cancel{AttemptID: a.ID}})
		} else {
			a.cancel()
		}
	}
	d.finish(j, store.Cancelled, codeCancelled, reason, nil)
	d.pump(time.Now())
	return true
}

// waitingReason says why a job is still queued.
func (d *Dispatcher) waitingReason(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if j := d.jobs[id]; j != nil && j.Status == store.Queued {
		return j.waiting
	}
	return ""
}

// run drives everything that depends on time.
func (d *Dispatcher) run() {
	t := time.NewTicker(d.cfg.Tick)
	defer t.Stop()
	var lastRevoked, lastExpiry time.Time
	for {
		select {
		case <-d.stopped.Done():
			return
		case now := <-t.C:
			if now.Sub(lastRevoked) >= 5*d.cfg.Tick {
				d.dropRevoked()
				lastRevoked = now
			}
			if now.Sub(lastExpiry) >= time.Hour {
				if n, err := d.store.ExpireResults(now.Add(-d.cfg.Retention).UnixMilli()); err != nil {
					d.save(err)
				} else if n > 0 {
					d.log.Info("removed old results", "jobs", n)
				}
				lastExpiry = now
			}
			d.tick(now)
		}
	}
}

func (d *Dispatcher) tick(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.attempts {
		if a.worker != nil && now.After(a.lease) {
			d.failAttempt(a, codeLeaseExpired, fmt.Sprintf("no progress for %s", a.leaseLen.Round(time.Second)), true)
		}
	}
	for _, w := range d.workers {
		if now.Sub(w.seen) > d.cfg.DropAfter {
			w.close("no heartbeat")
		}
	}
	d.pump(now)
}

// dropRevoked also covers workers revoked through the command line.
func (d *Dispatcher) dropRevoked() {
	rows, err := d.store.Workers()
	if err != nil {
		d.save(err)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range rows {
		if w := d.workers[r.ID]; w != nil && r.RevokedAt > 0 {
			w.close("revoked")
		}
	}
}
