package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/store"
)

const (
	helloTimeout = 15 * time.Second
	writeTimeout = 30 * time.Second
	maxFrame     = 64 << 20
)

// workerConn is one connected agent. Its fields are guarded by the dispatcher's mutex.
type workerConn struct {
	id, name  string
	hb        protocol.Heartbeat
	seen      time.Time
	since     time.Time
	saved     time.Time
	attempts  map[string]*attempt
	closing   bool
	out       chan protocol.Message
	interrupt context.CancelCauseFunc
}

// post queues a message without blocking. It reports false if the worker is too far behind.
func (w *workerConn) post(m protocol.Message) bool {
	select {
	case w.out <- m:
		return true
	default:
		return false
	}
}

// close ends the connection. The connection's own goroutine then cleans up.
func (w *workerConn) close(reason string) {
	w.closing = true
	w.interrupt(errors.New(reason))
}

func (d *Dispatcher) connect(w *workerConn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if old := d.workers[w.id]; old != nil {
		old.close("replaced by a newer connection")
		d.drop(old, "the worker reconnected")
	}
	d.workers[w.id] = w
	d.touch(w)
	d.log.Info("worker connected", "worker", w.name, "os", w.hb.OS, "arch", w.hb.Arch, "models", len(w.hb.Models))
	d.pump(time.Now())
}

func (d *Dispatcher) disconnect(w *workerConn, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.workers[w.id] == w {
		delete(d.workers, w.id)
		d.log.Warn("worker disconnected", "worker", w.name, "reason", reason, "jobs_affected", len(w.attempts))
	}
	d.drop(w, reason)
	d.pump(time.Now())
}

// drop fails everything a connection was working on.
func (d *Dispatcher) drop(w *workerConn, reason string) {
	for _, a := range w.attempts {
		d.failAttempt(a, codeWorkerLost, w.name+" disconnected: "+reason, true)
	}
}

func (d *Dispatcher) heartbeat(w *workerConn, h protocol.Heartbeat) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.hb = h
	d.touch(w)
	d.pump(time.Now())
}

func (d *Dispatcher) touch(w *workerConn) {
	w.seen = time.Now()
	if w.seen.Sub(w.saved) < 30*time.Second {
		return
	}
	w.saved = w.seen
	d.save(d.store.SeenWorker(store.Worker{ID: w.id, OS: w.hb.OS, Arch: w.hb.Arch, CPUCores: w.hb.CPUCores, TotalRAM: w.hb.TotalRAM,
		AgentVersion: w.hb.AgentVersion, LastSeenAt: w.seen.UnixMilli()}))
}

// cleanName makes a name chosen by another machine safe to log and display.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	if s == "" {
		return "worker"
	}
	return s
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	var req protocol.JoinRequest
	if err := readJSON(w, r, 16<<10, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	wk, cred, err := s.store.Join(req.Token, store.Worker{Name: cleanName(req.Name), OS: cleanName(req.OS), Arch: cleanName(req.Arch), AgentVersion: cleanName(req.AgentVersion)})
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "invalid_token", "this join token is wrong, expired or already used")
		return
	}
	if err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("worker joined", "worker", wk.Name, "id", wk.ID)
	writeJSON(w, http.StatusOK, protocol.JoinResponse{WorkerID: wk.ID, Credential: cred})
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	row, err := s.store.WorkerByCredential(bearer(r))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.internal(w, err)
			return
		}
		writeError(w, http.StatusUnauthorized, "invalid_credential", "unknown or revoked worker")
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has answered already
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(maxFrame)

	// Not tied to the request context, which some servers end early for hijacked connections.
	ctx, cancel := context.WithCancelCause(s.d.stopped)
	defer cancel(nil)

	read := func(ctx context.Context) (protocol.Message, error) {
		var m protocol.Message
		_, b, err := conn.Read(ctx)
		if err != nil {
			return m, err
		}
		return m, json.Unmarshal(b, &m)
	}
	hello, stop := context.WithTimeout(ctx, helloTimeout)
	first, err := read(hello)
	stop()
	if err != nil || first.Heartbeat == nil {
		_ = conn.Close(websocket.StatusProtocolError, "expected a heartbeat")
		return
	}
	if v := first.Heartbeat.Protocol; v != protocol.Version {
		s.log.Warn("worker refused: different protocol version", "worker", row.Name, "worker_version", v, "server_version", protocol.Version)
		_ = conn.Close(websocket.StatusProtocolError, fmt.Sprintf("protocol version %d is needed, update the agent", protocol.Version))
		return
	}
	now := time.Now()
	wc := &workerConn{id: row.ID, name: row.Name, hb: *first.Heartbeat, seen: now, since: now, attempts: map[string]*attempt{},
		out: make(chan protocol.Message, 64), interrupt: cancel}
	s.d.connect(wc)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-wc.out:
				b, err := json.Marshal(m)
				if err == nil {
					wctx, stop := context.WithTimeout(ctx, writeTimeout)
					err = conn.Write(wctx, websocket.MessageText, b)
					stop()
				}
				if err != nil {
					cancel(fmt.Errorf("write failed: %w", err))
					return
				}
			}
		}
	}()

	for {
		m, err := read(ctx)
		if err != nil {
			if cause := context.Cause(ctx); cause != nil {
				err = cause
			}
			cancel(err)
			s.d.disconnect(wc, err.Error())
			return
		}
		switch {
		case m.Type == protocol.TypeHeartbeat && m.Heartbeat != nil:
			s.d.heartbeat(wc, *m.Heartbeat)
		case m.Type == protocol.TypeProgress && m.Progress != nil:
			s.d.progress(wc, *m.Progress)
		case m.Type == protocol.TypeResult && m.Result != nil:
			s.d.result(wc, *m.Result)
		}
	}
}
