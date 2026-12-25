package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JoanathanPS/swindle/internal/cloud"
	"github.com/JoanathanPS/swindle/internal/fake"
	"github.com/JoanathanPS/swindle/internal/protocol"
	"github.com/JoanathanPS/swindle/internal/store"
)

func TestAuth(t *testing.T) {
	p := newPool(t, fastConfig())
	for _, c := range []struct{ method, path, key string }{
		{"GET", "/v1/models", ""}, {"GET", "/v1/models", "wp_wrong"}, {"GET", "/v1/models", "admin"},
		{"POST", "/v1/chat/completions", ""}, {"POST", "/v1/embeddings", ""}, {"POST", "/v1/jobs", ""}, {"GET", "/v1/jobs/x", ""},
		{"GET", "/metrics", p.key}, {"GET", "/admin/api/state", p.key}, {"POST", "/admin/api/keys", ""}, {"POST", "/admin/api/tokens", p.key},
		{"GET", "/worker/connect", p.key}, {"POST", "/worker/join", ""},
	} {
		if res, b := p.do(c.method, c.path, `{"token":"wpj_wrong"}`, "Authorization", "Bearer "+c.key); res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s with %q: %d %s", c.method, c.path, c.key, res.StatusCode, b)
		}
	}
	if res, _ := p.do("GET", "/healthz", "", "Authorization", ""); res.StatusCode != 200 {
		t.Error("healthz needs no key")
	}
}

func TestChatStreamAndEmbeddings(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "pc", Models: []protocol.Model{llama, embedder}, Do: func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		if a.Kind == protocol.KindEmbed {
			w.Result(protocol.Result{AttemptID: a.AttemptID, OK: true, Output: json.RawMessage(`{"object":"list","data":[{"embedding":[1,2]}]}`)})
			return
		}
		fake.Answer("Hello there friend")(ctx, w, a)
	}})
	res, b := p.do("POST", "/v1/chat/completions", chatBody)
	if res.StatusCode != 200 || text(t, json.RawMessage(b)) != "Hello there friend" || res.Header.Get("X-Workpool-Served-By") != "pc" {
		t.Fatal(res.StatusCode, b, res.Header)
	}
	res, b = p.do("POST", "/v1/chat/completions", streamBody)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" || !strings.HasSuffix(b, "data: [DONE]\n\n") ||
		strings.Count(b, "data: ") != 5 || strings.Contains(b, `"choices":[]`) {
		t.Fatal(res.StatusCode, b)
	}
	_, b = p.do("POST", "/v1/chat/completions", strings.Replace(streamBody, `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1))
	if !strings.Contains(b, `"choices":[]`) {
		t.Fatal("usage chunk missing", b)
	}
	res, b = p.do("POST", "/v1/embeddings", `{"input":"x"}`)
	if res.StatusCode != 200 || !strings.Contains(b, `[1,2]`) || res.Header.Get("X-Workpool-Model") != "embeddinggemma:latest" {
		t.Fatal(res.StatusCode, b)
	}
	// Live content is never stored.
	jobs, _ := p.st.Jobs(store.JobFilter{Limit: 10})
	for _, j := range jobs {
		if full, _ := p.st.JobByID(j.ID, ""); full.Request != "" || full.Result != "" || full.Status != store.Succeeded {
			t.Fatalf("%+v", full)
		}
	}
	if len(jobs) != 4 {
		t.Fatal(len(jobs))
	}
}

func TestBadRequests(t *testing.T) {
	p := newPool(t, fastConfig())
	for _, c := range []struct {
		path, body, code string
		header           []string
	}{
		{"/v1/chat/completions", `{`, "bad_request", nil},
		{"/v1/chat/completions", `{"model":"auto"}`, "bad_request", nil},
		{"/v1/chat/completions", chatBody, "unknown_task", []string{headerTask, "poetry"}},
		{"/v1/chat/completions", strings.Replace(chatBody, "auto", "llama3.2:3b", 1), "model_not_allowed", []string{headerTask, "quiz"}},
		{"/v1/chat/completions", strings.Replace(chatBody, "auto", "gemma3:4b", 1), "model_not_allowed", []string{headerTask, "code"}},
		{"/v1/chat/completions", chatBody, "bad_request", []string{headerLocalOnly, "maybe"}},
		{"/v1/embeddings", `{"input":""}`, "bad_request", nil},
		{"/v1/embeddings", `{"input":"a","model":"gemma3:4b"}`, "model_not_allowed", nil},
		{"/v1/jobs", `{"type":"video","request":{}}`, "bad_request", nil},
		{"/v1/jobs", `{"request":` + chatBody + `,"expect":{"format":"xml"}}`, "bad_request", nil},
		{"/v1/jobs", `{"request":` + chatBody + `,"typo":1}`, "bad_request", nil},
		{"/v1/jobs", `{"request":` + chatBody + `,"queue_timeout_s":-1}`, "bad_request", nil},
	} {
		res, b := p.do("POST", c.path, c.body, c.header...)
		if res.StatusCode != 400 || !strings.Contains(b, `"code":"`+c.code+`"`) {
			t.Errorf("%s %s: %d %s", c.path, c.body, res.StatusCode, b)
		}
	}
	if n, _ := p.st.JobCounts(); len(n) != 0 {
		t.Error("rejected requests must not leave jobs", n)
	}
}

func TestLiveWithoutWorkers(t *testing.T) {
	p := newPool(t, fastConfig())
	start := time.Now()
	res, b := p.do("POST", "/v1/chat/completions", chatBody)
	if res.StatusCode != 503 || !strings.Contains(b, "no worker is connected") || !strings.Contains(b, "cloud overflow is off") || res.Header.Get("Retry-After") == "" {
		t.Fatal(res.StatusCode, b)
	}
	if time.Since(start) > time.Second {
		t.Fatal("must fail at once when waiting is pointless")
	}
}

func TestLiveWaitsForBusyWorker(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "pc", Models: []protocol.Model{llama}, Do: func(_ context.Context, w *fake.Worker, a protocol.Assign) {
		w.Tokens(a, "one two", 50*time.Millisecond)
		w.Finish(a)
	}})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if res, b := p.do("POST", "/v1/chat/completions", chatBody); res.StatusCode != 200 {
				t.Error(res.StatusCode, b)
			}
		})
	}
	wg.Wait()
}

func TestWorkerKilledMidJob(t *testing.T) {
	p := newPool(t, fastConfig())
	var first atomic.Bool
	do := func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		if first.CompareAndSwap(false, true) {
			w.Tokens(a, "partial answer", time.Millisecond)
			w.Kill()
			return
		}
		fake.Answer("complete")(ctx, w, a)
	}
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: do})
	p.worker(&fake.Worker{Name: "b", Models: []protocol.Model{gemma}, Do: do})
	v := p.want(p.submit(quizJob), store.Succeeded, 2)
	if v.Attempts[0].ErrorCode != codeWorkerLost || text(t, v.Result) != "complete" || v.Attempts[0].WorkerID == v.Attempts[1].WorkerID {
		t.Fatalf("%+v", v)
	}
}

func TestFrozenWorkerLosesItsJob(t *testing.T) {
	cfg := fastConfig()
	cfg.DropAfter = time.Hour // so that only the lease can notice
	p := newPool(t, cfg)
	var first atomic.Bool
	do := func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		if first.CompareAndSwap(false, true) {
			w.Freeze()
			return
		}
		fake.Answer("ok")(ctx, w, a)
	}
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: do})
	p.worker(&fake.Worker{Name: "b", Models: []protocol.Model{gemma}, Do: do})
	v := p.want(p.submit(quizJob), store.Succeeded, 2)
	if v.Attempts[0].ErrorCode != codeLeaseExpired {
		t.Fatalf("%+v", v.Attempts)
	}
}

func TestSilentConnectionIsDropped(t *testing.T) {
	cfg := fastConfig()
	cfg.MinLease = time.Hour // so that only the missing heartbeat can notice
	p := newPool(t, cfg)
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(_ context.Context, w *fake.Worker, _ protocol.Assign) { w.Freeze() }})
	id := p.submit(quizJob)
	p.eventually("attempt fails", func() bool {
		v := p.get(id)
		return len(v.Attempts) == 1 && v.Attempts[0].ErrorCode == codeWorkerLost && v.Status == store.Queued
	})
}

func TestProgressRenewsTheLease(t *testing.T) {
	p := newPool(t, fastConfig()) // 400 ms leases
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(_ context.Context, w *fake.Worker, a protocol.Assign) {
		w.Tokens(a, "a b c d e f", 200*time.Millisecond)
		w.Finish(a)
	}})
	p.want(p.submit(quizJob), store.Succeeded, 1)
}

func TestTwoFailuresEndTheJob(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: fake.Fail(protocol.ErrOllama)})
	v := p.want(p.submit(quizJob), store.Failed, 2)
	if s := fmt.Sprint(v.Error); !strings.Contains(s, "scripted failure") || !strings.Contains(s, "2 local attempts") {
		t.Fatal(s)
	}
}

// A machine whose Ollama is broken fails instantly. It must not eat the queue while
// the good machine is busy.
func TestBrokenWorkerDoesNotBurnTheQueue(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "broken", Models: []protocol.Model{gemma}, Do: fake.Fail(protocol.ErrOllama)})
	p.worker(&fake.Worker{Name: "good", Models: []protocol.Model{gemma}, Do: fake.Answer("fine")})
	var ids []string
	for range 25 {
		ids = append(ids, p.submit(quizJob))
	}
	for _, id := range ids {
		if v := p.final(id); v.Status != store.Succeeded {
			t.Fatalf("%+v", v)
		}
	}
}

func TestBadRequestIsNotRetried(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: fake.Fail(protocol.ErrRequest)})
	p.want(p.submit(quizJob), store.Failed, 1)
	if res, b := p.do("POST", "/v1/chat/completions", chatBody); res.StatusCode != 400 {
		t.Fatal(res.StatusCode, b)
	}
}

func TestInvalidOutputIsRetried(t *testing.T) {
	p := newPool(t, fastConfig())
	var n atomic.Int32
	w, _ := p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		answer := "```json\n" + goodCards + "\n```"
		if n.Add(1) == 1 {
			answer = `[{"question": "cut`
		}
		fake.Answer(answer)(ctx, w, a)
	}})
	v := p.want(p.submit(cardsJob), store.Succeeded, 2)
	if v.Attempts[0].ErrorCode != codeInvalid || text(t, v.Result) != goodCards {
		t.Fatalf("%+v %s", v.Attempts, v.Result)
	}
	if !strings.Contains(string(w.Assigned()[0].Request), `"json_schema"`) {
		t.Fatal("the schema should be passed on to Ollama")
	}
}

func TestLateAndDuplicateResultsAreIgnored(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		fake.Answer("first")(ctx, w, a)
		w.Tokens(a, "second", 0)
		w.Finish(a)
		w.Result(protocol.Result{AttemptID: "att_unknown", OK: true})
	}})
	id := p.submit(quizJob)
	v := p.want(id, store.Succeeded, 1)
	p.eventually("late results counted", func() bool {
		_, b := p.do("GET", "/metrics", "", "Authorization", "Bearer admin")
		return strings.Contains(b, "workpool_late_results_total 2")
	})
	if again := p.get(id); text(t, again.Result) != "first" || again.FinishedAt != v.FinishedAt {
		t.Fatalf("%s", again.Result)
	}
}

// One worker must not be able to end or feed another worker's attempt.
func TestWorkerCannotTouchForeignAttempts(t *testing.T) {
	p := newPool(t, fastConfig())
	got := make(chan protocol.Assign, 1)
	release := make(chan struct{})
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		got <- a
		<-release
		fake.Answer("real")(ctx, w, a)
	}})
	evil, _ := p.worker(&fake.Worker{Name: "evil", Models: nil})
	id := p.submit(quizJob)
	a := <-got
	evil.Tokens(a, "forged", 0)
	evil.Finish(a)
	time.Sleep(50 * time.Millisecond)
	close(release)
	if v := p.want(id, store.Succeeded, 1); text(t, v.Result) != "real" {
		t.Fatalf("%s", v.Result)
	}
}

func TestStreamRetriesBeforeFirstToken(t *testing.T) {
	p := newPool(t, fastConfig())
	var n atomic.Int32
	do := func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		if n.Add(1) == 1 {
			w.Chunk(a, `{"id":"c","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`)
			time.Sleep(20 * time.Millisecond)
			w.Kill()
			return
		}
		fake.Answer("clean start")(ctx, w, a)
	}
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{llama}, Do: do})
	p.worker(&fake.Worker{Name: "b", Models: []protocol.Model{llama}, Do: do})
	res, b := p.do("POST", "/v1/chat/completions", streamBody)
	if res.StatusCode != 200 || strings.Contains(b, "error") || strings.Count(b, `"role"`) != 1 || !strings.HasSuffix(b, "[DONE]\n\n") {
		t.Fatal(res.StatusCode, b)
	}
}

func TestStreamErrorsAfterFirstToken(t *testing.T) {
	p := newPool(t, fastConfig())
	do := func(_ context.Context, w *fake.Worker, a protocol.Assign) {
		w.Tokens(a, "half an ", time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		w.Kill()
	}
	a, _ := p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{llama}, Do: do})
	b2, _ := p.worker(&fake.Worker{Name: "b", Models: []protocol.Model{llama}, Do: do})
	_, b := p.do("POST", "/v1/chat/completions", streamBody)
	if !strings.Contains(b, `"code":"stream_interrupted"`) || strings.Contains(b, "[DONE]") || strings.Count(b, "half") != 1 {
		t.Fatal(b)
	}
	if n := len(a.Assigned()) + len(b2.Assigned()); n != 1 {
		t.Fatal("a half-sent answer must not be restarted, got attempts:", n)
	}
}

func TestClientDisconnectStopsTheWorker(t *testing.T) {
	p := newPool(t, fastConfig())
	w, _ := p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{llama}, Do: func(_ context.Context, w *fake.Worker, a protocol.Assign) {
		w.Tokens(a, strings.Repeat("word ", 100), 10*time.Millisecond)
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", p.http.URL+"/v1/chat/completions", strings.NewReader(chatBody))
	req.Header.Set("Authorization", "Bearer "+p.key)
	if res, err := http.DefaultClient.Do(req); err == nil {
		_ = res.Body.Close()
		t.Fatal("expected a timeout")
	}
	if len(w.Assigned()) != 1 {
		t.Fatal("not assigned")
	}
	p.eventually("job is cancelled", func() bool {
		c, _ := p.st.JobCounts()
		return c[store.Cancelled] == 1
	})
}

func TestCancelAndOwnership(t *testing.T) {
	p := newPool(t, fastConfig())
	id := p.submit(quizJob)
	if v := p.get(id); v.Status != store.Queued || !strings.Contains(v.Waiting, "no worker is connected") {
		t.Fatalf("%+v", v)
	}
	_, other, err := p.st.CreateAPIKey("other")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"GET", "DELETE"} {
		if res, _ := p.do(m, "/v1/jobs/"+id, "", "Authorization", "Bearer "+other); res.StatusCode != 404 {
			t.Fatal("another key reached the job with", m)
		}
	}
	if _, b := p.do("GET", "/v1/jobs", "", "Authorization", "Bearer "+other); strings.Contains(b, id) {
		t.Fatal("another key can list the job")
	}
	if p.get(id).Status != store.Queued {
		t.Fatal("another key cancelled the job")
	}
	if res, b := p.do("DELETE", "/v1/jobs/"+id, ""); res.StatusCode != 200 || p.parse(b).Status != store.Cancelled {
		t.Fatal(b)
	}
	if _, b := p.do("GET", "/v1/jobs?status=cancelled", ""); !strings.Contains(b, id) {
		t.Fatal(b)
	}
}

func TestRestartKeepsTheQueue(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(context.Context, *fake.Worker, protocol.Assign) {}})
	running, queued := p.submit(quizJob), p.submit(cardsJob)
	p.eventually("first job runs", func() bool { return p.get(running).Status == store.Running })
	p.shutdown()
	p.start()
	p.worker(&fake.Worker{Name: "b", Models: []protocol.Model{gemma}, Do: fake.Answer(goodCards)})
	p.want(running, store.Succeeded, 2)
	p.want(queued, store.Succeeded, 1)
}

func TestRevokedWorkerIsCutOff(t *testing.T) {
	p := newPool(t, fastConfig())
	w, cred := p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: fake.Answer("x")})
	ws, _ := p.st.Workers()
	if res, b := p.do("DELETE", "/admin/api/workers/"+ws[0].ID, "", "Authorization", "Bearer admin"); res.StatusCode != 204 {
		t.Fatal(res.StatusCode, b)
	}
	p.eventually("disconnected", func() bool {
		p.srv.d.mu.Lock()
		defer p.srv.d.mu.Unlock()
		return len(p.srv.d.workers) == 0
	})
	if err := w.Dial(context.Background(), p.http.URL, cred); err == nil {
		t.Fatal("a revoked worker connected again")
	}
}

// Phase 3 acceptance: 50 mixed jobs at once, with broken output and a dying worker.
func TestFiftyMixedJobs(t *testing.T) {
	p := newPool(t, fastConfig())
	var cards atomic.Int32
	do := func(ctx context.Context, w *fake.Worker, a protocol.Assign) {
		switch {
		case a.Kind == protocol.KindEmbed:
			w.Result(protocol.Result{AttemptID: a.AttemptID, OK: true, Output: json.RawMessage(`{"data":[{"embedding":[1]}]}`)})
		// Only jobs with a schema can notice broken JSON, so count those: 1st, 11th, 21st ...
		case strings.Contains(string(a.Request), `"json_schema"`) && cards.Add(1)%10 == 1:
			fake.Answer(`[{"question": "broken`)(ctx, w, a)
		default:
			fake.Answer(goodCards)(ctx, w, a)
		}
	}
	doomed, cred := p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma, embedder}, Do: do})
	p.worker(&fake.Worker{Name: "b", Models: []protocol.Model{gemma, llama, embedder}, Do: do})
	var ids []string
	for i := range 50 {
		switch i % 5 {
		case 0, 1:
			ids = append(ids, p.submit(cardsJob))
		case 2:
			ids = append(ids, p.submit(quizJob))
		case 3:
			ids = append(ids, p.submit(`{"task":"summary","request":`+chatBody+`}`))
		case 4:
			ids = append(ids, p.submit(`{"type":"embeddings","request":{"input":["a","b"]}}`))
		}
	}
	doomed.Kill()
	time.Sleep(50 * time.Millisecond)
	_ = doomed.Dial(p.ctx, p.http.URL, cred)
	code := p.submit(`{"task":"code","request":` + chatBody + `}`)
	ok, retried := 0, 0
	for _, id := range ids {
		v := p.final(id)
		if v.Status == store.Succeeded {
			ok++
		}
		if len(v.Attempts) > 1 {
			retried++
		}
	}
	if ok < 45 || retried == 0 {
		t.Fatalf("%d of 50 succeeded, %d retried", ok, retried)
	}
	// With the cloud off nothing can ever run a code job, so it must not wait.
	if v := p.final(code); v.Status != store.Failed || len(v.Attempts) != 0 {
		t.Fatalf("%+v", v)
	}
}

// Cloud

type fakeCloud struct {
	*httptest.Server
	calls  atomic.Int32
	status atomic.Int32
	body   atomic.Value
}

func newCloud(t *testing.T, name string, limit int) (*fakeCloud, *cloud.Provider) {
	c := &fakeCloud{}
	c.status.Store(200)
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.calls.Add(1)
		if s := int(c.status.Load()); s != 200 {
			http.Error(w, `{"error":{"message":"scripted"}}`, s)
			return
		}
		if r.Header.Get("Authorization") != "Bearer k" || r.URL.Path != "/chat/completions" {
			http.Error(w, "bad call", 400)
			return
		}
		var v map[string]any
		_ = json.NewDecoder(r.Body).Decode(&v)
		c.body.Store(v)
		_, _ = fmt.Fprint(w, `data: {"id":"x","choices":[{"index":0,"delta":{"content":"from the cloud"},"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"id":"x","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(c.Close)
	return c, &cloud.Provider{Name: name, BaseURL: c.URL, Key: "k", Model: "m", DailyLimit: limit, FirstToken: 2 * time.Second}
}

// Phase 4 acceptance: no workers means cloud, and no quota means a clear 503.
func TestCloudOverflowAndQuota(t *testing.T) {
	c, prov := newCloud(t, "groq", 2)
	p := newPool(t, fastConfig(), prov)
	for range 2 {
		res, b := p.do("POST", "/v1/chat/completions", strings.Replace(chatBody, `{"model"`, `{"options":{"num_ctx":1},"model"`, 1))
		if res.StatusCode != 200 || text(t, json.RawMessage(b)) != "from the cloud" || res.Header.Get("X-Workpool-Served-By") != "groq" {
			t.Fatal(res.StatusCode, b)
		}
	}
	if v := c.body.Load().(map[string]any); v["options"] != nil || v["model"] != "m" {
		t.Fatal("unsupported fields must be dropped", v)
	}
	res, b := p.do("POST", "/v1/chat/completions", chatBody)
	if res.StatusCode != 503 || !strings.Contains(b, "daily limit of 2 requests is used up") || c.calls.Load() != 2 {
		t.Fatal(res.StatusCode, b, c.calls.Load())
	}
	u, _ := p.st.CloudUsage(5)
	if len(u) != 1 || u[0].Requests != 2 || u[0].Tokens != 6 {
		t.Fatalf("%+v", u)
	}
}

func TestCloudIsNeverUsedAgainstTheRules(t *testing.T) {
	c, prov := newCloud(t, "groq", 100)
	p := newPool(t, fastConfig(), prov)
	if res, b := p.do("POST", "/v1/chat/completions", chatBody, headerLocalOnly, "true"); res.StatusCode != 503 || !strings.Contains(b, "local-only") {
		t.Fatal(res.StatusCode, b)
	}
	if res, _ := p.do("POST", "/v1/embeddings", `{"input":"a"}`); res.StatusCode != 503 {
		t.Fatal(res.StatusCode)
	}
	if v := p.get(p.submit(quizJob)); v.Status != store.Queued {
		t.Fatal("an async job goes to the cloud only after its queue timeout", v.Status)
	}
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{llama}, Do: fake.Answer("local")})
	if _, b := p.do("POST", "/v1/chat/completions", chatBody); text(t, json.RawMessage(b)) != "local" {
		t.Fatal("local workers come first", b)
	}
	if n := c.calls.Load(); n != 0 {
		t.Fatal("the cloud was called", n)
	}
}

func TestAsyncJobsReachTheCloud(t *testing.T) {
	_, prov := newCloud(t, "groq", 100)
	p := newPool(t, fastConfig(), prov)
	// Queue timeout.
	p.want(p.submit(strings.Replace(quizJob, `{"task"`, `{"queue_timeout_s":0.1,"task"`, 1)), store.Succeeded, 1)
	// Tasks no local model can do go straight there.
	p.want(p.submit(`{"task":"code","request":`+chatBody+`}`), store.Succeeded, 1)
	// Two failed local attempts.
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: fake.Fail(protocol.ErrOllama)})
	if v := p.want(p.submit(quizJob), store.Succeeded, 3); v.ServedBy != "groq" {
		t.Fatalf("%+v", v)
	}
}

func TestCloudFailureFallsBack(t *testing.T) {
	c1, p1 := newCloud(t, "groq", 100)
	c2, p2 := newCloud(t, "gemini", 100)
	c1.status.Store(429)
	p := newPool(t, fastConfig(), p1, p2)
	// The next provider takes over.
	if res, b := p.do("POST", "/v1/chat/completions", chatBody); res.StatusCode != 200 || res.Header.Get("X-Workpool-Served-By") != "gemini" {
		t.Fatal(res.StatusCode, b)
	}
	// A rate-limited provider is left alone for a while.
	if p.do("POST", "/v1/chat/completions", chatBody); c1.calls.Load() != 1 {
		t.Fatal("the rate limit was ignored")
	}
	// A named cloud model that fails falls back to a local worker.
	c2.status.Store(500)
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{llama}, Do: fake.Answer("local")})
	res, b := p.do("POST", "/v1/chat/completions", strings.Replace(chatBody, "auto", "gemini/m", 1))
	if res.StatusCode != 200 || text(t, json.RawMessage(b)) != "local" {
		t.Fatal(res.StatusCode, b)
	}
}

func TestAdminHidesContent(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: fake.Answer("SECRET answer")})
	id := p.submit(strings.Replace(quizJob, "hi", "SECRET question", 1))
	p.want(id, store.Succeeded, 1)
	for _, path := range []string{"/admin/api/state", "/admin/api/jobs/" + id, "/metrics"} {
		res, b := p.do("GET", path, "", "Authorization", "Bearer admin")
		if res.StatusCode != 200 || strings.Contains(b, "SECRET") {
			t.Errorf("%s: %d %s", path, res.StatusCode, b)
		}
	}
	if j, _ := p.st.JobByID(id, ""); j.Request != "" {
		t.Error("the prompt should be removed once the job is done")
	}
}

func TestLearnsSpeedAndRAM(t *testing.T) {
	p := newPool(t, fastConfig())
	p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: func(_ context.Context, w *fake.Worker, a protocol.Assign) {
		w.Tokens(a, "text", 0)
		w.Chunk(a, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
		w.Result(protocol.Result{AttemptID: a.AttemptID, OK: true, Timing: protocol.Timing{TotalMS: 11000, TTFTMS: 1000, PromptTokens: 100, OutputTokens: 101, WasLoaded: true, PeakRAM: 6 * gb}})
	}})
	p.want(p.submit(quizJob), store.Succeeded, 1)
	sp, _ := p.st.Speeds()
	if len(sp) != 1 || sp[0].OutputTPS != 10 || sp[0].PromptTPS != 100 {
		t.Fatalf("%+v", sp)
	}
	if f, _ := p.st.Footprints(); f["gemma3:4b"] != 6*gb {
		t.Fatal(f)
	}
}

func TestLogsHoldContentOnlyInDebugMode(t *testing.T) {
	for _, on := range []bool{false, true} {
		cfg := fastConfig()
		cfg.LogContent = on
		p := newPool(t, cfg)
		var buf syncBuffer
		p.srv.d.mu.Lock()
		p.srv.d.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		p.srv.d.mu.Unlock()
		p.worker(&fake.Worker{Name: "a", Models: []protocol.Model{gemma}, Do: fake.Answer("OUTPUTTEXT")})
		p.want(p.submit(strings.Replace(quizJob, "hi", "PROMPTTEXT", 1)), store.Succeeded, 1)
		if res, b := p.do("POST", "/v1/chat/completions", strings.Replace(chatBody, "hi", "LIVETEXT", 1)); res.StatusCode != 200 {
			t.Fatal(b)
		}
		for _, w := range []string{"PROMPTTEXT", "LIVETEXT", "OUTPUTTEXT"} {
			if got := strings.Contains(buf.String(), w); got != on {
				t.Errorf("debug logging %v, but %s in the log: %v", on, w, got)
			}
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
