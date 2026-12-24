package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/JoanathanPS/swindle/internal/ollama"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

// ErrRejected means the coordinator does not know this worker, so retrying is pointless.
var ErrRejected = errors.New("the coordinator rejected this worker: it was revoked or removed; join again with a new token")

// Timings can be shortened by tests.
type Timings struct {
	Heartbeat  time.Duration
	Ping       time.Duration // interval, and also the time allowed for the answer
	Write      time.Duration
	KeepAlive  time.Duration // lease renewal while no tokens arrive
	FirstToken time.Duration // loading the model and reading the prompt
	Stall      time.Duration // silence after the first token
	MinBackoff time.Duration
	MaxBackoff time.Duration
	Sample     time.Duration // memory sampling
}

// DefaultTimings suit real machines.
func DefaultTimings() Timings {
	return Timings{Heartbeat: 5 * time.Second, Ping: 10 * time.Second, Write: 30 * time.Second, KeepAlive: 10 * time.Second,
		FirstToken: 5 * time.Minute, Stall: 90 * time.Second, MinBackoff: time.Second, MaxBackoff: time.Minute, Sample: time.Second}
}

// Agent keeps one connection to the coordinator and runs the jobs it sends.
type Agent struct {
	cfg    Config
	server *url.URL
	ollama *ollama.Client
	sys    System
	t      Timings
	log    *slog.Logger
	// AllowExposed skips the check that Ollama cannot be reached from other machines.
	AllowExposed bool

	mu         sync.Mutex
	running    map[string]context.CancelCauseFunc
	models     []protocol.Model // last successful list
	exposed    string
	checked    bool // exposure was checked since Ollama last came up
	ollamaDown bool // last logged state
	sysMu      sync.Mutex
}

// New prepares an agent. It does not connect yet.
func New(cfg Config, server *url.URL, oc *ollama.Client, log *slog.Logger) *Agent {
	return &Agent{cfg: cfg, server: server, ollama: oc, sys: &realSystem{}, t: DefaultTimings(), log: log,
		running: map[string]context.CancelCauseFunc{}}
}

// Override replaces the machine readings and timings, for tests and demos.
func (a *Agent) Override(sys System, t Timings) {
	if sys != nil {
		a.sys = sys
	}
	a.t = t
}

// Run connects and reconnects until ctx ends or the coordinator rejects the worker.
func (a *Agent) Run(ctx context.Context) error {
	backoff := a.t.MinBackoff
	for {
		start := time.Now()
		err := a.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrRejected) {
			return err
		}
		if time.Since(start) > 3*a.t.Ping {
			backoff = a.t.MinBackoff // the connection worked for a while
		}
		// Jitter stops many workers from reconnecting at the same moment.
		wait := backoff/2 + rand.N(backoff)
		a.log.Warn("not connected, will retry", "error", err, "retry_in", wait.Round(100*time.Millisecond).String())
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		backoff = min(backoff*2, a.t.MaxBackoff)
	}
}

func (a *Agent) session(parent context.Context) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)

	u := a.server.JoinPath("/worker/connect")
	dialCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	conn, res, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{
		HTTPClient: noRedirect,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + a.cfg.Credential}},
	})
	stop()
	if err != nil {
		if res != nil && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
			return ErrRejected
		}
		return err
	}
	conn.SetReadLimit(64 << 20)
	defer func() { _ = conn.CloseNow() }()

	s := &session{agent: a, conn: conn, ctx: ctx}
	var wg sync.WaitGroup
	defer wg.Wait() // jobs must be gone before the next session reports "idle"
	defer cancel(errors.New("connection closed"))

	if err := s.send(protocol.Message{Type: protocol.TypeHeartbeat, Heartbeat: a.heartbeat(ctx)}); err != nil {
		return err
	}
	a.log.Info("connected", "server", a.server.String())
	wg.Go(func() {
		s.every(ctx, a.t.Heartbeat, func() error {
			return s.send(protocol.Message{Type: protocol.TypeHeartbeat, Heartbeat: a.heartbeat(ctx)})
		}, cancel)
	})
	wg.Go(func() {
		s.every(ctx, a.t.Ping, func() error {
			// Notices a pulled network cable, which closes no connection by itself.
			pctx, stop := context.WithTimeout(ctx, a.t.Ping)
			defer stop()
			return conn.Ping(pctx)
		}, cancel)
	})

	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
			if websocket.CloseStatus(err) == websocket.StatusPolicyViolation {
				return ErrRejected
			}
			return err
		}
		var m protocol.Message
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("unreadable message from the coordinator: %w", err)
		}
		switch {
		case m.Type == protocol.TypeAssign && m.Assign != nil:
			wg.Go(func() { a.handle(ctx, s, *m.Assign) })
		case m.Type == protocol.TypeCancel && m.Cancel != nil:
			a.mu.Lock()
			if stop := a.running[m.Cancel.AttemptID]; stop != nil {
				stop(errCancelled)
			}
			a.mu.Unlock()
		}
	}
}

type session struct {
	agent *Agent
	conn  *websocket.Conn
	ctx   context.Context // ends with the connection
}

// send must not be given a job's context: cancelling a write that is under way
// closes the whole connection, so one cancelled job would drop the worker.
func (s *session) send(m protocol.Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(s.ctx, s.agent.t.Write)
	defer stop()
	return s.conn.Write(ctx, websocket.MessageText, b)
}

func (s *session) every(ctx context.Context, d time.Duration, f func() error, fail context.CancelCauseFunc) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := f(); err != nil {
				fail(fmt.Errorf("connection lost: %w", err))
				return
			}
		}
	}
}

func (a *Agent) busy() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.running)
}

func (a *Agent) heartbeat(ctx context.Context) *protocol.Heartbeat {
	total, free, err := a.sys.RAM()
	if err != nil {
		a.log.Error("cannot read RAM", "error", err)
	}
	h := &protocol.Heartbeat{Protocol: protocol.Version, AgentVersion: Version, OS: runtime.GOOS, Arch: runtime.GOARCH,
		CPUCores: a.sys.Cores(), TotalRAM: total, FreeRAM: free, Running: a.busy(), MaxConcurrency: a.cfg.MaxConcurrency, AllowPull: a.cfg.AllowPull}
	h.Models, err = a.refresh(ctx)
	h.OllamaUp = err == nil
	if err != nil {
		h.OllamaError = err.Error()
	}
	return h
}

// refresh lists the models and checks that Ollama is private whenever it comes up.
func (a *Agent) refresh(ctx context.Context) ([]protocol.Model, error) {
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	models, err := a.ollama.Models(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil && len(a.running) > 0 && a.models != nil {
		return a.models, nil // a machine at full load can be slow to answer
	}
	if err != nil {
		if !a.ollamaDown {
			a.log.Warn("Ollama is not answering; is it running?", "url", a.cfg.OllamaURL)
		}
		a.ollamaDown, a.checked = true, false
		return nil, errors.New("Ollama is not answering")
	}
	if !a.checked && !a.AllowExposed {
		a.exposed = a.ollama.Exposed(ctx)
		if a.exposed != "" {
			a.log.Error("Ollama accepts connections from other machines, so this worker takes no jobs. Unset OLLAMA_HOST and restart Ollama", "address", a.exposed)
		}
	}
	if a.ollamaDown && a.exposed == "" {
		a.log.Info("Ollama is available", "models", len(models))
	}
	a.ollamaDown, a.checked = false, a.exposed == "" // keep checking until it is fixed
	a.models = models
	if a.exposed != "" {
		return nil, errors.New("Ollama is reachable from other machines")
	}
	return models, nil
}

// Preflight fails if Ollama is up and open to the network.
func (a *Agent) Preflight(ctx context.Context) error {
	if a.AllowExposed {
		return nil
	}
	if addr := a.ollama.Exposed(ctx); addr != "" {
		return fmt.Errorf("Ollama answers on %s, so other machines can use it without a password.\n"+
			"Remove the OLLAMA_HOST setting (or set it to 127.0.0.1) and restart Ollama.\n"+
			"To run anyway, pass --unsafe-ollama", addr) //nolint:staticcheck // shown to the user as is
	}
	return nil
}
