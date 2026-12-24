package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/JoanathanPS/swindle/internal/protocol"
)

// Worker is a scripted agent. It speaks the real protocol over a real connection.
type Worker struct {
	Name    string
	Models  []protocol.Model
	FreeRAM int64
	Max     int
	// Do handles one assignment. It runs in its own goroutine.
	Do func(ctx context.Context, w *Worker, a protocol.Assign)

	mu       sync.Mutex
	conn     *websocket.Conn
	running  int
	assigned []protocol.Assign
	stop     context.CancelFunc
	quiet    bool
}

// Dial connects and returns once the first heartbeat is sent.
func (w *Worker) Dial(ctx context.Context, server, credential string) error {
	conn, _, err := websocket.Dial(ctx, server+"/worker/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + credential}}})
	if err != nil {
		return err
	}
	conn.SetReadLimit(64 << 20)
	ctx, stop := context.WithCancel(ctx)
	w.mu.Lock()
	w.conn, w.stop, w.running, w.quiet = conn, stop, 0, false
	w.mu.Unlock()
	w.Beat()
	go func() {
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				stop()
				return
			}
			var m protocol.Message
			if json.Unmarshal(b, &m) == nil && m.Assign != nil {
				w.mu.Lock()
				w.running++
				w.assigned = append(w.assigned, *m.Assign)
				w.mu.Unlock()
				go w.Do(ctx, w, *m.Assign)
			}
		}
	}()
	go func() {
		for ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
			w.Beat()
		}
	}()
	return nil
}

// Send writes a message and ignores errors, as the test looks at the outcome.
func (w *Worker) Send(m protocol.Message) {
	w.mu.Lock()
	conn, quiet := w.conn, w.quiet
	w.mu.Unlock()
	if quiet {
		return
	}
	b, _ := json.Marshal(m)
	_ = conn.Write(context.Background(), websocket.MessageText, b)
}

// Beat sends a heartbeat.
func (w *Worker) Beat() {
	w.mu.Lock()
	h := &protocol.Heartbeat{Protocol: protocol.Version, AgentVersion: "fake", OS: "test", Arch: "test", CPUCores: 4, TotalRAM: 16 << 30,
		FreeRAM: w.FreeRAM, OllamaUp: true, Models: w.Models, Running: w.running, MaxConcurrency: max(w.Max, 1)}
	w.mu.Unlock()
	w.Send(protocol.Message{Type: protocol.TypeHeartbeat, Heartbeat: h})
}

// Kill drops the connection without a goodbye.
func (w *Worker) Kill() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stop()
	_ = w.conn.CloseNow()
}

// Freeze keeps the connection open but sends nothing more, like a pulled network cable.
func (w *Worker) Freeze() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.quiet = true
}

// Assigned returns what the worker was asked to do so far.
func (w *Worker) Assigned() []protocol.Assign {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]protocol.Assign(nil), w.assigned...)
}

// Tokens streams text word by word.
func (w *Worker) Tokens(a protocol.Assign, text string, delay time.Duration) {
	for i, word := range strings.SplitAfter(text, " ") {
		role := ""
		if i == 0 {
			role = `"role":"assistant",`
		}
		c, _ := json.Marshal(word)
		w.Chunk(a, fmt.Sprintf(`{"id":"c","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{%s"content":%s},"finish_reason":null}]}`, a.Model, role, c))
		time.Sleep(delay)
	}
}

// Chunk sends one raw stream chunk.
func (w *Worker) Chunk(a protocol.Assign, raw string) {
	w.Send(protocol.Message{Type: protocol.TypeProgress, Progress: &protocol.Progress{AttemptID: a.AttemptID, Chunks: []json.RawMessage{json.RawMessage(raw)}}})
}

// Finish ends the stream and reports success.
func (w *Worker) Finish(a protocol.Assign) {
	w.Chunk(a, `{"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	w.Chunk(a, `{"id":"c","choices":[],"usage":{"prompt_tokens":40,"completion_tokens":20,"total_tokens":60}}`)
	w.Result(protocol.Result{AttemptID: a.AttemptID, OK: true, Timing: protocol.Timing{TotalMS: 200, TTFTMS: 50, PromptTokens: 40, OutputTokens: 20, WasLoaded: true}})
}

// Result reports the end of an attempt and frees the slot.
func (w *Worker) Result(r protocol.Result) {
	w.mu.Lock()
	w.running = max(w.running-1, 0)
	w.mu.Unlock()
	w.Send(protocol.Message{Type: protocol.TypeResult, Result: &r})
	w.Beat()
}

// Answer returns a script that always replies with text.
func Answer(text string) func(context.Context, *Worker, protocol.Assign) {
	return func(_ context.Context, w *Worker, a protocol.Assign) {
		w.Tokens(a, text, time.Millisecond)
		w.Finish(a)
	}
}

// Fail returns a script that always reports an error.
func Fail(code string) func(context.Context, *Worker, protocol.Assign) {
	return func(_ context.Context, w *Worker, a protocol.Assign) {
		w.Result(protocol.Result{AttemptID: a.AttemptID, ErrorCode: code, Error: "scripted failure"})
	}
}
