package coordinator

import (
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"time"

	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/secret"
	"github.com/JoanathanPS/swindle/internal/store"
)

//go:embed web
var webFiles embed.FS

func (s *Server) adminRoutes() {
	web, err := fs.Sub(webFiles, "web")
	if err != nil {
		panic(err) // the files are part of the binary
	}
	page := func(name, kind string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			b, err := fs.ReadFile(web, name)
			if err != nil {
				s.internal(w, err)
				return
			}
			h := w.Header()
			h.Set("Content-Type", kind)
			h.Set("Cache-Control", "no-cache")
			h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
			h.Set("Referrer-Policy", "no-referrer")
			_, _ = w.Write(b)
		}
	}
	// The page itself holds no data. Everything it shows needs the admin key.
	s.mux.HandleFunc("GET /admin", page("index.html", "text/html; charset=utf-8"))
	s.mux.HandleFunc("GET /admin/app.js", page("app.js", "text/javascript; charset=utf-8"))
	s.mux.HandleFunc("GET /admin/style.css", page("style.css", "text/css; charset=utf-8"))

	s.mux.HandleFunc("GET /metrics", s.admin(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		s.d.writeMetrics(w)
	}))
	s.mux.HandleFunc("GET /admin/api/state", s.admin(s.handleState))
	s.mux.HandleFunc("GET /admin/api/jobs/{id}", s.admin(func(w http.ResponseWriter, r *http.Request) { s.showJob(w, r.PathValue("id"), "") }))
	s.mux.HandleFunc("DELETE /admin/api/jobs/{id}", s.admin(func(w http.ResponseWriter, r *http.Request) {
		if !s.d.cancelJob(r.PathValue("id"), "cancelled by the admin") {
			writeError(w, http.StatusNotFound, "not_found", "this job is not waiting or running")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	s.mux.HandleFunc("POST /admin/api/keys", s.admin(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if err := readJSON(w, r, 4096, &req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		k, plain, err := s.store.CreateAPIKey(cleanName(req.Name))
		if err != nil {
			s.internal(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": k.ID, "name": k.Name, "key": plain})
	}))
	s.mux.HandleFunc("DELETE /admin/api/keys/{id}", s.admin(func(w http.ResponseWriter, r *http.Request) {
		s.revoked(w, s.store.RevokeAPIKey(r.PathValue("id")))
	}))
	s.mux.HandleFunc("POST /admin/api/tokens", s.admin(func(w http.ResponseWriter, _ *http.Request) {
		tok, err := s.store.CreateJoinToken(TokenTTL)
		if err != nil {
			s.internal(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "expires_in_s": int(TokenTTL.Seconds())})
	}))
	s.mux.HandleFunc("DELETE /admin/api/workers/{id}", s.admin(func(w http.ResponseWriter, r *http.Request) {
		err := s.store.RevokeWorker(r.PathValue("id"))
		if err == nil {
			s.d.dropRevoked()
		}
		s.revoked(w, err)
	}))
}

// TokenTTL is how long a join token stays valid.
const TokenTTL = 24 * time.Hour

func (s *Server) revoked(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "unknown or already revoked")
	case err != nil:
		s.internal(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hash, err := s.store.Setting(AdminKeySetting)
		if err != nil {
			s.internal(w, err)
			return
		}
		if hash == "" || !secret.Match(bearer(r), hash) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "invalid_admin_key", "missing or wrong admin key")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		h(w, r)
	}
}

type modelView struct {
	protocol.Model
	OutputTPS float64 `json:"output_tps,omitempty"`
	PromptTPS float64 `json:"prompt_tps,omitempty"`
}

type workerView struct {
	store.Worker
	Connected   bool              `json:"connected"`
	ConnectedAt int64             `json:"connected_at,omitempty"`
	HeartbeatAt int64             `json:"heartbeat_at,omitempty"`
	FreeRAM     int64             `json:"free_ram,omitempty"`
	OllamaUp    bool              `json:"ollama_up"`
	OllamaError string            `json:"ollama_error,omitempty"`
	Running     int               `json:"running"`
	Max         int               `json:"max_concurrency,omitempty"`
	PausedUntil int64             `json:"paused_until,omitempty"`
	Models      []modelView       `json:"models"`
	Stats       store.WorkerStats `json:"stats"`
}

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	workers, err1 := s.store.Workers()
	stats, err2 := s.store.StatsByWorker()
	jobs, err3 := s.store.Jobs(store.JobFilter{Limit: 60})
	counts, err4 := s.store.JobCounts()
	usage, err5 := s.store.CloudUsage(14)
	keys, err6 := s.store.APIKeys()
	if err := errors.Join(err1, err2, err3, err4, err5, err6); err != nil {
		s.internal(w, err)
		return
	}
	names := map[string]string{}
	out := make([]workerView, 0, len(workers))
	s.d.mu.Lock()
	for _, row := range workers {
		names[row.ID] = row.Name
		if row.RevokedAt > 0 {
			continue
		}
		v := workerView{Worker: row, Stats: stats[row.ID], Models: []modelView{}}
		if c := s.d.workers[row.ID]; c != nil {
			v.Connected, v.ConnectedAt, v.HeartbeatAt = true, c.since.UnixMilli(), c.seen.UnixMilli()
			v.FreeRAM, v.TotalRAM, v.OllamaUp, v.OllamaError = c.hb.FreeRAM, c.hb.TotalRAM, c.hb.OllamaUp, c.hb.OllamaError
			v.Running, v.Max, v.LastSeenAt = max(len(c.attempts), c.hb.Running), c.hb.MaxConcurrency, v.HeartbeatAt
			for _, m := range c.hb.Models {
				sp := s.d.speeds[row.ID][m.Name]
				v.Models = append(v.Models, modelView{m, sp.Output, sp.Prompt})
			}
		}
		if h := s.d.health[row.ID]; h != nil && h.until.After(time.Now()) {
			v.PausedUntil = h.until.UnixMilli()
		}
		out = append(out, v)
	}
	list := views(jobs)
	for i := range list {
		if j := s.d.jobs[list[i].ID]; j != nil {
			list[i].Waiting = j.waiting
			if j.active != nil {
				list[i].ServedBy = s.d.servedBy(j.active)
				list[i].UsedModel = j.active.Model
			}
		}
	}
	s.d.mu.Unlock()
	slices.SortStableFunc(out, func(a, b workerView) int {
		switch {
		case a.Connected == b.Connected:
			return 0
		case a.Connected:
			return -1
		default:
			return 1
		}
	})
	providers := []map[string]any{}
	for _, p := range s.d.cloud {
		providers = append(providers, map[string]any{"name": p.Name, "model": p.Model, "daily_limit": p.DailyLimit})
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": Version, "now": store.Now(), "today": time.Now().UTC().Format(time.DateOnly),
		"workers": out, "worker_names": names, "jobs": list, "counts": counts, "cloud": providers, "cloud_usage": usage, "keys": keys})
}
