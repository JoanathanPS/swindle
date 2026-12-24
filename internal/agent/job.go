package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/JoanathanPS/swindle/internal/ollama"
	"github.com/JoanathanPS/swindle/internal/openai"
	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

var (
	errCancelled = errors.New("cancelled")
	errTimeout   = errors.New("the job took too long")
	errNoToken   = errors.New("no output before the first-token limit")
	errStalled   = errors.New("the model stopped producing output")
	errLowMemory = errors.New("stopped because the machine was running out of RAM")
	errPull      = errors.New("model download failed")
)

// handle runs one attempt and always reports a result while the connection lasts.
func (a *Agent) handle(parent context.Context, s *session, as protocol.Assign) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	res := protocol.Result{AttemptID: as.AttemptID}

	a.mu.Lock()
	if len(a.running) >= a.cfg.MaxConcurrency {
		a.mu.Unlock()
		res.ErrorCode, res.Error = protocol.ErrBusy, "the worker is already busy"
		_ = s.send(protocol.Message{Type: protocol.TypeResult, Result: &res})
		return
	}
	a.running[as.AttemptID] = cancel
	a.mu.Unlock()

	log := a.log.With("attempt", as.AttemptID, "model", as.Model, "kind", as.Kind)
	log.Info("job started")
	start := time.Now()
	r := &run{agent: a, s: s, as: as, cancel: cancel, start: start}
	err := r.do(ctx)
	if cause := context.Cause(ctx); err != nil && cause != nil {
		err = cause // the reason we stopped, not the broken request it caused
	}
	res.Output, res.Timing = r.output, r.timing
	res.Timing.TotalMS = time.Since(start).Milliseconds()

	a.mu.Lock()
	delete(a.running, as.AttemptID)
	a.mu.Unlock()

	if err == nil {
		res.OK = true
		log.Info("job finished", "seconds", time.Since(start).Seconds(), "output_tokens", res.Timing.OutputTokens)
	} else {
		res.ErrorCode, res.Error = code(err), err.Error()
		log.Warn("job failed", "code", res.ErrorCode, "error", err)
	}
	if errors.Is(err, errLowMemory) {
		uctx, stop := context.WithTimeout(parent, 20*time.Second)
		if err := a.ollama.Unload(uctx, as.Model); err != nil {
			log.Warn("could not unload the model", "error", err)
		}
		stop()
	}
	if parent.Err() != nil {
		return // the coordinator already treats this attempt as lost
	}
	if err := s.send(protocol.Message{Type: protocol.TypeResult, Result: &res}); err != nil {
		log.Warn("could not deliver the result", "error", err)
		return
	}
	// Report the slot and the RAM right away instead of at the next heartbeat.
	_ = s.send(protocol.Message{Type: protocol.TypeHeartbeat, Heartbeat: a.heartbeat(parent)})
}

func code(err error) string {
	var se *ollama.StatusError
	switch {
	case errors.Is(err, errCancelled):
		return protocol.ErrCancelled
	case errors.Is(err, errTimeout):
		return protocol.ErrTimeout
	case errors.Is(err, errNoToken), errors.Is(err, errStalled):
		return protocol.ErrStalled
	case errors.Is(err, errLowMemory):
		return protocol.ErrLowMemory
	case errors.Is(err, errPull):
		return protocol.ErrPull
	case errors.As(err, &se) && se.Status == http.StatusBadRequest:
		return protocol.ErrRequest
	default:
		return protocol.ErrOllama
	}
}

type run struct {
	agent  *Agent
	s      *session
	as     protocol.Assign
	cancel context.CancelCauseFunc
	start  time.Time
	output json.RawMessage
	timing protocol.Timing
	peak   atomic.Int64
}

func (r *run) progress(ctx context.Context, chunks ...json.RawMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return r.s.send(protocol.Message{Type: protocol.TypeProgress, Progress: &protocol.Progress{AttemptID: r.as.AttemptID, Chunks: chunks}})
}

func (r *run) do(ctx context.Context) error {
	a := r.agent
	if r.as.TimeoutMS > 0 {
		t := time.AfterFunc(time.Duration(r.as.TimeoutMS)*time.Millisecond, func() { r.cancel(errTimeout) })
		defer t.Stop()
	}

	// While there is no output, tell the coordinator that work goes on.
	bg, stop := context.WithCancel(ctx)
	defer stop()
	go r.s.every(bg, a.t.KeepAlive, func() error { return r.progress(bg) }, func(error) {})
	go r.watchMemory(bg)

	if r.as.Pull {
		if !a.cfg.AllowPull {
			return errors.Join(errPull, errors.New("this worker does not allow downloads"))
		}
		if err := a.ollama.Pull(ctx, r.as.Model, func() {}); err != nil {
			return errors.Join(errPull, err)
		}
	}
	models, err := a.ollama.Models(ctx)
	if err != nil {
		return err
	}
	for _, m := range models {
		if policy.Canonical(m.Name) == policy.Canonical(r.as.Model) {
			r.timing.WasLoaded = m.LoadedBytes > 0
		}
	}
	for _, m := range r.as.Unload {
		if err := a.ollama.Unload(ctx, m); err != nil {
			return err
		}
	}

	// The limits below start once the machine is ready to run the model.
	limit := time.AfterFunc(a.t.FirstToken, func() { r.cancel(errNoToken) })
	defer limit.Stop()
	begin := time.Now()
	if r.as.Kind == protocol.KindEmbed {
		limit.Stop() // a batch gives no sign of life until it is done; the total limit applies
		r.output, err = a.ollama.Embed(ctx, r.as.Request)
		if err == nil {
			var u struct {
				Usage openai.Usage `json:"usage"`
			}
			_ = json.Unmarshal(r.output, &u)
			r.timing.PromptTokens = u.Usage.PromptTokens
		}
	} else {
		err = r.chat(ctx, begin, limit)
	}
	if err != nil {
		return err
	}
	r.attributePeak(ctx)
	return nil
}

func (r *run) chat(ctx context.Context, begin time.Time, limit *time.Timer) error {
	var asm openai.Assembler
	var stall *time.Timer
	err := r.agent.ollama.Chat(ctx, r.as.Request, func(chunk json.RawMessage) error {
		info, err := asm.Add(chunk)
		if err != nil {
			return err
		}
		if info.Output && r.timing.TTFTMS == 0 {
			r.timing.TTFTMS = max(time.Since(begin).Milliseconds(), 1)
			limit.Stop()
			stall = time.AfterFunc(r.agent.t.Stall, func() { r.cancel(errStalled) })
		} else if stall != nil {
			stall.Reset(r.agent.t.Stall)
		}
		return r.progress(ctx, chunk)
	})
	if stall != nil {
		stall.Stop()
	}
	u := asm.Usage()
	r.timing.PromptTokens, r.timing.OutputTokens = u.PromptTokens, u.CompletionTokens
	if err == nil && !asm.Finished() {
		return errors.New("Ollama ended the answer without a finish reason")
	}
	return err
}

// watchMemory records Ollama's memory use and stops the job before the machine locks up.
func (r *run) watchMemory(ctx context.Context) {
	a := r.agent
	t := time.NewTicker(a.t.Sample)
	defer t.Stop()
	low := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, free, err := a.sys.RAM(); err == nil && free < a.cfg.MinFreeRAMMB<<20 {
			if low++; low >= 3 {
				r.cancel(errLowMemory)
				return
			}
		} else {
			low = 0
		}
		a.sysMu.Lock()
		used := a.sys.OllamaRAM(ctx)
		a.sysMu.Unlock()
		r.peak.Store(max(r.peak.Load(), used))
	}
}

// attributePeak reports the peak only if no other model was loaded, because
// Ollama's memory cannot be split between models.
func (r *run) attributePeak(ctx context.Context) {
	models, err := r.agent.ollama.Models(ctx)
	if err != nil {
		return
	}
	for _, m := range models {
		if m.LoadedBytes > 0 && policy.Canonical(m.Name) != policy.Canonical(r.as.Model) {
			return
		}
	}
	r.timing.PeakRAM = r.peak.Load()
}
