package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JoanathanPS/swindle/internal/coordinator"
	"github.com/JoanathanPS/swindle/internal/fake"
	"github.com/JoanathanPS/swindle/internal/ollama"
	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/store"
)

type fakeSystem struct{ free atomic.Int64 }

func (*fakeSystem) Cores() int                      { return 4 }
func (s *fakeSystem) RAM() (int64, int64, error)    { return 16 << 30, s.free.Load(), nil }
func (*fakeSystem) OllamaRAM(context.Context) int64 { return 3 << 30 }

type rig struct {
	t      *testing.T
	st     *store.Store
	server *httptest.Server
	ollama *fake.Ollama
	sys    *fakeSystem
	key    string
	cfg    *Config
	stop   context.CancelFunc
	ended  chan error
}

func newRig(t *testing.T, change func(*Timings)) *rig {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	cc := coordinator.DefaultConfig()
	cc.Tick, cc.Cooldown = 20*time.Millisecond, 20*time.Millisecond
	log := slog.New(slog.DiscardHandler)
	srv, err := coordinator.New(ctx, cc, st, pol, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, st: st, server: httptest.NewServer(srv), sys: &fakeSystem{}, stop: stop, ended: make(chan error, 1)}
	r.sys.free.Store(12 << 30)
	r.ollama = &fake.Ollama{Models: []protocol.Model{{Name: "llama3.2:3b", SizeBytes: 1 << 20}, {Name: "gemma3:4b", SizeBytes: 1 << 20}, {Name: "embeddinggemma:latest", SizeBytes: 1 << 20}}}
	oh := httptest.NewServer(r.ollama)
	_, r.key, _ = st.CreateAPIKey("t")

	tok, _ := st.CreateJoinToken(time.Hour)
	base, _, err := CheckServer(r.server.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.cfg, err = Join(ctx, base, tok, "test machine"); err != nil {
		t.Fatal(err)
	}
	r.cfg.OllamaURL = oh.URL
	oc, err := ollama.New(oh.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	a := New(*r.cfg, base, oc, log)
	tm := DefaultTimings()
	tm.Heartbeat, tm.MinBackoff, tm.MaxBackoff, tm.Sample, tm.KeepAlive = 50*time.Millisecond, 10*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond, 50*time.Millisecond
	if change != nil {
		change(&tm)
	}
	a.Override(r.sys, tm)
	go func() { r.ended <- a.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		r.server.CloseClientConnections()
		oh.CloseClientConnections()
		r.server.Close()
		oh.Close()
		srv.Wait()
		_ = st.Close()
	})
	r.eventually(func() bool { _, b := r.do("GET", "/v1/models", ""); return strings.Contains(b, "gemma3:4b") })
	return r
}

func (r *rig) eventually(ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	r.t.Fatal("never happened")
}

func (r *rig) do(method, path, body string) (int, string) {
	r.t.Helper()
	req, _ := http.NewRequest(method, r.server.URL+path, bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+r.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

const chat = `{"model":"llama3.2:3b","messages":[{"role":"user","content":"hello"}]}`

func TestEndToEnd(t *testing.T) {
	r := newRig(t, nil)
	if c, b := r.do("POST", "/v1/chat/completions", chat); c != 200 || !strings.Contains(b, "fake answer to: hello") {
		t.Fatal(c, b)
	}
	if c, b := r.do("POST", "/v1/chat/completions", strings.Replace(chat, `{`, `{"stream":true,`, 1)); c != 200 || !strings.Contains(b, "[DONE]") {
		t.Fatal(c, b)
	}
	if c, b := r.do("POST", "/v1/embeddings", `{"input":["a","b"]}`); c != 200 || strings.Count(b, `"embedding":[`) != 2 {
		t.Fatal(c, b[:min(len(b), 200)])
	}
}

func TestReconnects(t *testing.T) {
	r := newRig(t, nil)
	r.server.CloseClientConnections() // does not reach hijacked sockets, but drops idle ones
	r.eventually(func() bool { c, _ := r.do("POST", "/v1/chat/completions", chat); return c == 200 })
}

func TestRevokedAgentStops(t *testing.T) {
	r := newRig(t, nil)
	if err := r.st.RevokeWorker(r.cfg.WorkerID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-r.ended:
		if !errors.Is(err, ErrRejected) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent keeps trying after it was revoked")
	}
}

func TestHungModelIsReported(t *testing.T) {
	r := newRig(t, func(tm *Timings) { tm.FirstToken = 100 * time.Millisecond })
	r.ollama.TokenDelay = time.Hour
	if c, b := r.do("POST", "/v1/chat/completions", chat); c != 502 || !strings.Contains(b, "first-token") {
		t.Fatal(c, b)
	}
}

func TestLowMemoryStopsTheJobAndUnloads(t *testing.T) {
	r := newRig(t, nil)
	r.ollama.Reply = func(fake.ChatRequest) (string, bool) {
		r.sys.free.Store(50 << 20)
		return strings.Repeat("word ", 1000), true
	}
	r.ollama.TokenDelay = 20 * time.Millisecond
	_, b := r.do("POST", "/v1/jobs", `{"request":`+chat+`}`)
	id := strings.Split(b, `"`)[3]
	r.eventually(func() bool {
		_, b := r.do("GET", "/v1/jobs/"+id, "")
		return strings.Contains(b, `"error_code":"low_memory"`)
	})
	r.eventually(func() bool { return len(r.ollama.Loaded()) == 0 })
}

func TestMakesRoomForAnotherModel(t *testing.T) {
	r := newRig(t, nil)
	if c, b := r.do("POST", "/v1/chat/completions", chat); c != 200 {
		t.Fatal(c, b)
	}
	// Just under what gemma3 needs, and the idle llama holds the rest.
	r.sys.free.Store((4468+1024)<<20 - 1000)
	time.Sleep(300 * time.Millisecond) // several heartbeats
	r.eventually(func() bool {
		c, _ := r.do("POST", "/v1/chat/completions", strings.Replace(chat, "llama3.2:3b", "gemma3:4b", 1))
		return c == 200
	})
	if l := r.ollama.Loaded(); len(l) != 1 || l[0] != "gemma3:4b" {
		t.Fatal(l)
	}
}

func TestCheckServer(t *testing.T) {
	for _, c := range []struct {
		url               string
		insecure, ok, war bool
	}{
		{"https://pool.example.com", false, true, false},
		{"http://127.0.0.1:8090", false, true, false},
		{"http://192.168.1.10:8090", false, true, true},
		{"http://mypc:8090", false, true, true},
		{"http://100.100.1.2:8090", false, true, false},
		{"http://pool.example.com", false, false, false},
		{"http://8.8.8.8", false, false, false},
		{"http://pool.example.com", true, true, true},
		{"pool.example.com", false, false, false},
	} {
		_, w, err := CheckServer(c.url, c.insecure)
		if (err == nil) != c.ok || (w != "") != c.war {
			t.Errorf("%+v: warning %q, error %v", c, w, err)
		}
	}
}

func TestConfigFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x", "agent.json")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "join") {
		t.Fatal(err)
	}
	c := Config{Server: "https://a", Credential: "c", Name: "n", OllamaURL: ollama.DefaultURL, MaxConcurrency: 2, MinFreeRAMMB: 150}
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(p); err != nil || *got != c {
		t.Fatal(got, err)
	}
	if fi, _ := os.Stat(p); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
}
