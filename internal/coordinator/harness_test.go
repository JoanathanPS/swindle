package coordinator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/JoanathanPS/swindle/internal/cloud"
	"github.com/JoanathanPS/swindle/internal/fake"
	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/store"
)

const gb = 1 << 30

var (
	gemma    = protocol.Model{Name: "gemma3:4b", SizeBytes: 3 * gb}
	llama    = protocol.Model{Name: "llama3.2:3b", SizeBytes: 2 * gb}
	embedder = protocol.Model{Name: "embeddinggemma:latest", SizeBytes: gb / 2}
)

type pool struct {
	t     *testing.T
	st    *store.Store
	srv   *Server
	http  *httptest.Server
	key   string
	ctx   context.Context
	stop  context.CancelFunc
	db    string
	cfg   Config
	cloud []*cloud.Provider
}

func fastConfig() Config {
	c := DefaultConfig()
	c.Tick, c.MinLease, c.LeaseFactor = 20*time.Millisecond, 400*time.Millisecond, 0
	c.HeartbeatMax, c.DropAfter = 500*time.Millisecond, time.Second
	c.LiveWait, c.Cooldown = 2*time.Second, 50*time.Millisecond
	return c
}

func newPool(t *testing.T, cfg Config, providers ...*cloud.Provider) *pool {
	t.Helper()
	p := &pool{t: t, db: filepath.Join(t.TempDir(), "t.db"), cfg: cfg, cloud: providers}
	p.start()
	_, key, err := p.st.CreateAPIKey("test")
	if err != nil {
		t.Fatal(err)
	}
	p.key = key
	if err := SetAdminKey(p.st, "admin"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.shutdown)
	return p
}

func (p *pool) start() {
	p.t.Helper()
	st, err := store.Open(p.db)
	if err != nil {
		p.t.Fatal(err)
	}
	pol, err := policy.Load("")
	if err != nil {
		p.t.Fatal(err)
	}
	p.ctx, p.stop = context.WithCancel(context.Background())
	p.st = st
	p.srv, err = New(p.ctx, p.cfg, st, pol, p.cloud, slog.New(slog.DiscardHandler))
	if err != nil {
		p.t.Fatal(err)
	}
	p.http = httptest.NewServer(p.srv)
}

func (p *pool) shutdown() {
	p.stop()
	p.http.CloseClientConnections()
	p.http.Close()
	p.srv.Wait()
	_ = p.st.Close()
}

// worker joins and connects a scripted worker and waits until it is registered.
func (p *pool) worker(w *fake.Worker) (*fake.Worker, string) {
	p.t.Helper()
	tok, err := p.st.CreateJoinToken(time.Hour)
	if err != nil {
		p.t.Fatal(err)
	}
	row, cred, err := p.st.Join(tok, store.Worker{Name: w.Name})
	if err != nil {
		p.t.Fatal(err)
	}
	if w.FreeRAM == 0 {
		w.FreeRAM = 16 * gb
	}
	p.dial(w, cred, row.ID)
	return w, cred
}

func (p *pool) dial(w *fake.Worker, cred, id string) {
	p.t.Helper()
	if err := w.Dial(p.ctx, p.http.URL, cred); err != nil {
		p.t.Fatal(err)
	}
	p.eventually("worker connected", func() bool {
		p.srv.d.mu.Lock()
		defer p.srv.d.mu.Unlock()
		return p.srv.d.workers[id] != nil && !p.srv.d.workers[id].closing
	})
}

func (p *pool) eventually(what string, ok func() bool) {
	p.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	p.t.Fatal("never happened: " + what)
}

func (p *pool) do(method, path, body string, header ...string) (*http.Response, string) {
	p.t.Helper()
	req, err := http.NewRequest(method, p.http.URL+path, bytes.NewBufferString(body))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func (p *pool) submit(body string) string {
	p.t.Helper()
	res, b := p.do("POST", "/v1/jobs", body)
	if res.StatusCode != http.StatusAccepted {
		p.t.Fatalf("submit: %d %s", res.StatusCode, b)
	}
	return p.parse(b).ID
}

func (p *pool) parse(b string) jobView {
	p.t.Helper()
	var v jobView
	if err := json.Unmarshal([]byte(b), &v); err != nil {
		p.t.Fatalf("%v: %s", err, b)
	}
	return v
}

func (p *pool) get(id string) jobView {
	p.t.Helper()
	_, b := p.do("GET", "/v1/jobs/"+id, "")
	return p.parse(b)
}

func (p *pool) final(id string) jobView {
	p.t.Helper()
	var v jobView
	p.eventually("job "+id+" ends", func() bool { v = p.get(id); return store.Final(v.Status) })
	return v
}

func (p *pool) want(id, status string, attempts int) jobView {
	p.t.Helper()
	v := p.final(id)
	if v.Status != status || len(v.Attempts) != attempts {
		p.t.Fatalf("got %s after %d attempts (error %v, attempts %+v), want %s after %d", v.Status, len(v.Attempts), v.Error, v.Attempts, status, attempts)
	}
	return v
}

func text(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var r struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Choices) == 0 {
		t.Fatalf("not a chat response: %s", raw)
	}
	return r.Choices[0].Message.Content
}

const (
	chatBody   = `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`
	streamBody = `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	quizJob    = `{"task":"quiz","request":` + chatBody + `}`
	cardsJob   = `{"task":"flashcards","request":` + chatBody + `,"expect":{"format":"json","schema":{"type":"array","minItems":1,
		"items":{"type":"object","required":["question","answer"],"properties":{"question":{"type":"string"},"answer":{"type":"string"}}}}}}`
	goodCards = `[{"question": "q", "answer": "a"}]`
)
