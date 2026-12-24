package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/JoanathanPS/swindle/internal/cloud"
	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/secret"
	"github.com/JoanathanPS/swindle/internal/store"
)

const maxBody = 20 << 20

// AdminKeySetting is the settings row that holds the hash of the admin key.
const AdminKeySetting = "admin_key_hash"

// Server is the HTTP side of the coordinator.
type Server struct {
	store *store.Store
	d     *Dispatcher
	log   *slog.Logger
	mux   *http.ServeMux
	done  chan struct{}
}

// New restores the queue and starts the dispatcher. It stops when ctx ends.
func New(ctx context.Context, cfg Config, st *store.Store, pol *policy.File, providers []*cloud.Provider, log *slog.Logger) (*Server, error) {
	d, err := newDispatcher(ctx, cfg, st, pol, providers, log)
	if err != nil {
		return nil, err
	}
	s := &Server{store: st, d: d, log: log, mux: http.NewServeMux(), done: make(chan struct{})}
	s.routes()
	go func() {
		d.run()
		d.cloudRun.Wait()
		close(s.done)
	}()
	return s, nil
}

// Wait returns once background work has stopped. Cancel the context first.
func (s *Server) Wait() { <-s.done }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	s.mux.HandleFunc("POST /worker/join", s.handleJoin)
	s.mux.HandleFunc("GET /worker/connect", s.handleConnect)

	s.mux.HandleFunc("GET /v1/models", s.client(s.handleModels))
	s.mux.HandleFunc("POST /v1/chat/completions", s.client(s.handleChat))
	s.mux.HandleFunc("POST /v1/embeddings", s.client(s.handleEmbeddings))
	s.mux.HandleFunc("POST /v1/jobs", s.client(s.handleCreateJob))
	s.mux.HandleFunc("GET /v1/jobs", s.client(s.handleListJobs))
	s.mux.HandleFunc("GET /v1/jobs/{id}", s.client(s.handleGetJob))
	s.mux.HandleFunc("DELETE /v1/jobs/{id}", s.client(s.handleCancelJob))
	s.adminRoutes()
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.Method == http.MethodGet {
			http.Redirect(w, r, "/admin", http.StatusFound)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"message":"internal error"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func errorBody(code, msg string, status int) map[string]any {
	kind := "server_error"
	if status < 500 {
		kind = "invalid_request_error"
	}
	return map[string]any{"error": map[string]any{"message": msg, "type": kind, "code": code, "param": nil}}
}

// writeError answers in the shape OpenAI clients expect.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody(code, msg, status))
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.log.Error("request failed", "error", err)
	writeError(w, http.StatusInternalServerError, codeInternal, "internal error; see the coordinator's log")
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	// A client that trickles its body must not hold the connection forever.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return nil, fmt.Errorf("the request is larger than %d MB", limit>>20)
	}
	return b, err
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	b, err := readBody(w, r, limit)
	if err != nil {
		return err
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func bearer(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

type clientHandler func(w http.ResponseWriter, r *http.Request, key store.APIKey)

func (s *Server) client(h clientHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := s.store.APIKeyByPlain(bearer(r))
		if errors.Is(err, store.ErrNotFound) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or wrong API key; send it as \"Authorization: Bearer wp_...\"")
			return
		}
		if err != nil {
			s.internal(w, err)
			return
		}
		h(w, r, key)
	}
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request, _ store.APIKey) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	out := []model{{"auto", "model", 0, "workpool"}}
	seen := map[string]bool{}
	s.d.mu.Lock()
	for _, w := range s.d.snapshot() {
		for _, m := range w.Models {
			if name := policy.Canonical(m.Name); !seen[name] {
				seen[name] = true
				out = append(out, model{name, "model", 0, "local"})
			}
		}
	}
	s.d.mu.Unlock()
	for _, p := range s.d.cloud {
		out = append(out, model{p.ID(), "model", 0, p.Name})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}

// Request headers that tune routing without changing the OpenAI body.
const (
	headerTask      = "X-Workpool-Task"
	headerLocalOnly = "X-Workpool-Local-Only"
)

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	s.live(w, r, key, protocol.KindChat)
}

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	s.live(w, r, key, protocol.KindEmbed)
}

func failStatus(code string) int {
	switch code {
	case codeNoCapacity:
		return http.StatusServiceUnavailable
	case protocol.ErrRequest:
		return http.StatusBadRequest
	case codeInternal:
		return http.StatusInternalServerError
	default:
		return http.StatusBadGateway
	}
}

func (s *Server) submit(w http.ResponseWriter, j *job, err error) bool {
	if err == nil {
		err = s.d.submit(j)
	}
	var re *requestError
	switch {
	case err == nil:
		return true
	case errors.As(err, &re):
		writeError(w, http.StatusBadRequest, re.code, re.msg)
	case errors.Is(err, errQueueFull):
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "queue_full", "too many jobs are waiting; try again later")
	default:
		s.internal(w, err)
	}
	return false
}

func (s *Server) live(w http.ResponseWriter, r *http.Request, key store.APIKey, kind string) {
	body, err := readBody(w, r, maxBody)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	localOnly, err := strconv.ParseBool(r.Header.Get(headerLocalOnly))
	if err != nil && r.Header.Get(headerLocalOnly) != "" {
		writeError(w, http.StatusBadRequest, "bad_request", headerLocalOnly+` must be "true" or "false"`)
		return
	}
	if s.d.cfg.LogContent {
		s.log.Debug("request content", "body", string(body))
	}
	j, err := s.d.prepare(store.Job{APIKeyID: key.ID, Live: true, Kind: kind, Task: r.Header.Get(headerTask), LocalOnly: localOnly}, body, nil)
	if err == nil {
		j.sink, j.stream = newSink(), j.req.Stream
	}
	if !s.submit(w, j, err) {
		return
	}
	// If the client goes away, stop generating.
	defer s.d.cancelJob(j.ID, "the client disconnected")

	h := w.Header()
	h.Set("X-Workpool-Job", j.ID)
	started := false
	rc := http.NewResponseController(w)
	for {
		chunks, model, by, end, err := j.sink.next(r.Context())
		if err != nil {
			return
		}
		if end == nil {
			if !started {
				started = true
				h.Set("X-Workpool-Model", model)
				h.Set("X-Workpool-Served-By", by)
				h.Set("Content-Type", "text/event-stream")
				h.Set("Cache-Control", "no-cache")
				h.Set("X-Accel-Buffering", "no")
			}
			for _, c := range chunks {
				if !j.req.IncludeUsage && usageOnly(c) {
					continue // the client did not ask for it and may not expect a chunk without choices
				}
				if _, err := fmt.Fprintf(w, "data: %s\n\n", c); err != nil {
					return
				}
			}
			if err := rc.Flush(); err != nil {
				return
			}
			continue
		}
		switch {
		case started && end.OK:
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case started:
			// OpenAI clients raise an error on this event. There is no [DONE] after it.
			b, _ := json.Marshal(errorBody(end.Code, end.Message, http.StatusBadGateway))
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		case end.OK:
			h.Set("X-Workpool-Model", end.Model)
			h.Set("X-Workpool-Served-By", end.ServedBy)
			if j.stream { // the model answered with no content at all
				h.Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			h.Set("Content-Type", "application/json")
			_, _ = w.Write(end.Response)
		default:
			status := failStatus(end.Code)
			if status == http.StatusServiceUnavailable {
				h.Set("Retry-After", "10")
			}
			writeError(w, status, end.Code, end.Message)
		}
		return
	}
}

func usageOnly(c json.RawMessage) bool {
	var v struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   json.RawMessage   `json:"usage"`
	}
	return json.Unmarshal(c, &v) == nil && len(v.Choices) == 0 && len(v.Usage) > 0
}

// jobRequest is the body of POST /v1/jobs.
type jobRequest struct {
	Type         string          `json:"type"`
	Task         string          `json:"task"`
	Request      json.RawMessage `json:"request"`
	Expect       json.RawMessage `json:"expect"`
	LocalOnly    bool            `json:"local_only"`
	QueueTimeout *float64        `json:"queue_timeout_s"`
}

// jobView is how a job looks to API clients.
type jobView struct {
	ID         string          `json:"id"`
	Object     string          `json:"object"`
	Type       string          `json:"type"`
	Task       string          `json:"task"`
	Model      string          `json:"model"`
	Status     string          `json:"status"`
	Waiting    string          `json:"waiting_for,omitempty"`
	ServedBy   string          `json:"served_by,omitempty"`
	UsedModel  string          `json:"served_model,omitempty"`
	Error      any             `json:"error,omitempty"`
	CreatedAt  int64           `json:"created_at_ms"`
	StartedAt  int64           `json:"started_at_ms,omitempty"`
	FinishedAt int64           `json:"finished_at_ms,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	Attempts   []store.Attempt `json:"attempts,omitempty"`
	Live       bool            `json:"live,omitempty"`
}

func view(j store.Job) jobView {
	v := jobView{ID: j.ID, Object: "job", Type: j.Kind, Task: j.Task, Model: j.Model, Status: j.Status, ServedBy: j.ServedBy, UsedModel: j.ServedModel,
		CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt, Result: json.RawMessage(j.Result), Live: j.Live}
	if j.Kind == protocol.KindEmbed {
		v.Type = "embeddings"
	}
	if j.Error != "" {
		v.Error = map[string]string{"code": j.ErrorCode, "message": j.Error}
	}
	return v
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	var req jobRequest
	if err := readJSON(w, r, maxBody, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	kind := map[string]string{"": protocol.KindChat, "chat": protocol.KindChat, "embeddings": protocol.KindEmbed}[req.Type]
	wait := s.d.cfg.QueueTimeout
	if req.QueueTimeout != nil {
		if *req.QueueTimeout < 0 || *req.QueueTimeout > s.d.cfg.MaxQueueTime.Seconds() {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("queue_timeout_s must be between 0 and %.0f", s.d.cfg.MaxQueueTime.Seconds()))
			return
		}
		wait = time.Duration(*req.QueueTimeout * float64(time.Second))
	}
	row := store.Job{APIKeyID: key.ID, Kind: kind, Task: req.Task, Request: string(req.Request), Expect: string(req.Expect),
		LocalOnly: req.LocalOnly, QueueTimeoutMS: wait.Milliseconds()}
	j, err := s.d.prepare(row, req.Request, req.Expect)
	if !s.submit(w, j, err) {
		return
	}
	got, err := s.store.JobByID(j.ID, key.ID)
	if err != nil {
		s.internal(w, err)
		return
	}
	w.Header().Set("Location", "/v1/jobs/"+j.ID)
	writeJSON(w, http.StatusAccepted, view(got))
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	s.showJob(w, r.PathValue("id"), key.ID)
}

func (s *Server) showJob(w http.ResponseWriter, id, keyID string) {
	j, err := s.store.JobByID(id, keyID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such job")
		return
	}
	if err != nil {
		s.internal(w, err)
		return
	}
	v := view(j)
	if v.Attempts, err = s.store.Attempts(id); err != nil {
		s.internal(w, err)
		return
	}
	if keyID == "" {
		v.Result = nil // the admin sees what happened, not what was said
	}
	v.Waiting = s.d.waitingReason(id)
	writeJSON(w, http.StatusOK, v)
}

func listLimit(r *http.Request) (int, error) {
	q := r.URL.Query().Get("limit")
	if q == "" {
		return 100, nil
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 1 || n > 1000 {
		return 0, errors.New("limit must be between 1 and 1000")
	}
	return n, nil
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	status := r.URL.Query().Get("status")
	switch status {
	case "", store.Queued, store.Running, store.Succeeded, store.Failed, store.Cancelled:
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "status must be queued, running, succeeded, failed or cancelled")
		return
	}
	n, err := listLimit(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	rows, err := s.store.Jobs(store.JobFilter{APIKeyID: key.ID, Status: status, AsyncOnly: true, Limit: n})
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": views(rows)})
}

func views(rows []store.Job) []jobView {
	out := make([]jobView, len(rows))
	for i, j := range rows {
		out[i] = view(j)
	}
	return out
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request, key store.APIKey) {
	id := r.PathValue("id")
	if _, err := s.store.JobByID(id, key.ID); err == nil {
		s.d.cancelJob(id, "cancelled by the client") // no effect on a finished job
	}
	s.showJob(w, id, key.ID)
}

// SetAdminKey stores the hash of an admin key.
func SetAdminKey(st *store.Store, key string) error {
	return st.SetSetting(AdminKeySetting, secret.Hash(key))
}
