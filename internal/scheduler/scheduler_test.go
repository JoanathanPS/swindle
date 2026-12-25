package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

var now = time.Unix(1_800_000_000, 0)

func params(t *testing.T) (Params, *policy.File) {
	t.Helper()
	f, err := policy.Load("")
	if err != nil {
		t.Fatal(err)
	}
	seeds := map[string]policy.Footprint{}
	for k, v := range f.Models {
		seeds[policy.Canonical(k)] = v
	}
	return Params{Margin: gb, LoadedFloor: 300 * mb, HeartbeatMax: 15 * time.Second, Seeds: seeds}, f
}

func llama() protocol.Model { return protocol.Model{Name: "llama3.2:3b", SizeBytes: 2 * gb} }
func gemma() protocol.Model { return protocol.Model{Name: "gemma3:4b", SizeBytes: 3400 * mb} }

func worker(id string, free int64, ms ...protocol.Model) Worker {
	return Worker{ID: id, Name: id, LastHeartbeat: now, OllamaUp: true, Models: ms, FreeRAM: free, Max: 1}
}

func job(f *policy.File, task string) Job {
	return Job{Kind: protocol.KindChat, Task: f.Tasks[task], PromptTokens: 400, OutputTokens: 150}
}

func want(t *testing.T, d Decision, id, model string) {
	t.Helper()
	if d.Best == nil {
		t.Fatalf("no choice: %v", d.Reasons)
	}
	if d.Best.WorkerID != id || d.Best.Model != model {
		t.Fatalf("got %s on %s, want %s on %s", d.Best.Model, d.Best.WorkerID, model, id)
	}
}

func wantNone(t *testing.T, d Decision, reason string) {
	t.Helper()
	if d.Best != nil || !strings.Contains(strings.Join(d.Reasons, "; "), reason) {
		t.Fatalf("got %+v, reasons %v, want reason %q", d.Best, d.Reasons, reason)
	}
}

func TestHardFilters(t *testing.T) {
	p, f := params(t)
	stale := worker("a", 16*gb, gemma())
	stale.LastHeartbeat = now.Add(-15 * time.Second)
	wantNone(t, Pick(job(f, "quiz"), []Worker{stale}, now, p), "no heartbeat")

	down := worker("a", 16*gb, gemma())
	down.OllamaUp = false
	wantNone(t, Pick(job(f, "quiz"), []Worker{down}, now, p), "Ollama is not available")

	wantNone(t, Pick(job(f, "quiz"), []Worker{worker("a", 16*gb, llama())}, now, p), "no installed model is allowed")
	wantNone(t, Pick(job(f, "code"), []Worker{worker("a", 16*gb, gemma())}, now, p), "no installed model is allowed")
	wantNone(t, Pick(job(f, "quiz"), nil, now, p), "no worker is connected")

	j := job(f, "chat")
	j.Model = "gemma3:4b"
	wantNone(t, Pick(j, []Worker{worker("a", 16*gb, llama())}, now, p), "gemma3:4b is not installed")

	busy := worker("a", 16*gb, gemma())
	busy.Running = 1
	d := Pick(job(f, "quiz"), []Worker{busy}, now, p)
	wantNone(t, d, "busy")
	if !d.Waiting {
		t.Fatal("a busy worker is worth waiting for")
	}
}

// The case that started this project: about 3 GB free killed both 4B models.
func TestRAM(t *testing.T) {
	p, f := params(t)
	wantNone(t, Pick(job(f, "quiz"), []Worker{worker("pc", 3*gb, gemma())}, now, p), "needs 5.4 GB free RAM")
	want(t, Pick(job(f, "quiz"), []Worker{worker("pc", 3*gb, gemma()), worker("laptop", 10*gb, gemma())}, now, p), "laptop", "gemma3:4b")

	loaded := gemma()
	loaded.LoadedBytes = 4 * gb
	want(t, Pick(job(f, "quiz"), []Worker{worker("pc", gb, loaded)}, now, p), "pc", "gemma3:4b")
	wantNone(t, Pick(job(f, "quiz"), []Worker{worker("pc", 200*mb, loaded)}, now, p), "is loaded but only")

	// An observed peak above the seed raises the bar.
	p.Peaks = map[string]int64{"gemma3:4b": 6 * gb}
	wantNone(t, Pick(job(f, "quiz"), []Worker{worker("pc", 6*gb, gemma())}, now, p), "needs 7.0 GB")
}

func TestUnloadsIdleModelToMakeRoom(t *testing.T) {
	p, f := params(t)
	other := llama()
	other.LoadedBytes = 3 * gb
	w := worker("pc", 3*gb, other, gemma())
	d := Pick(job(f, "quiz"), []Worker{w}, now, p)
	want(t, d, "pc", "gemma3:4b")
	if len(d.Best.Unload) != 1 || d.Best.Unload[0] != "llama3.2:3b" {
		t.Fatalf("unload %v", d.Best.Unload)
	}
	w.Max, w.Running = 2, 1
	wantNone(t, Pick(job(f, "quiz"), []Worker{w}, now, p), "needs")
}

// Measured on the 8 GB PC: it stayed idle for 5 minutes next to a full queue, because Ollama
// reports 642 MB for embeddinggemma while its process holds 1178 MB.
func TestUnloadCountsMeasuredRAM(t *testing.T) {
	p, f := params(t)
	embed := protocol.Model{Name: "embeddinggemma:latest", SizeBytes: 621 * mb, LoadedBytes: 642 * mb, Capabilities: []string{"embedding"}}
	w := worker("pc", 3050*mb, embed, llama())
	p.Peaks = map[string]int64{"llama3.2:3b": 2825 * mb}
	wantNone(t, Pick(job(f, "summary"), []Worker{w}, now, p), "needs 3.8 GB")
	p.Peaks["embeddinggemma:latest"] = 1170 * mb
	d := Pick(job(f, "summary"), []Worker{w}, now, p)
	want(t, d, "pc", "llama3.2:3b")
	if len(d.Best.Unload) != 1 || d.Best.Unload[0] != "embeddinggemma:latest" {
		t.Fatalf("unload %v", d.Best.Unload)
	}
}

func TestReservedRAM(t *testing.T) {
	p, f := params(t)
	w := worker("a", 8*gb, gemma())
	w.Max, w.Running, w.Reserved = 2, 1, 4*gb
	wantNone(t, Pick(job(f, "quiz"), []Worker{w}, now, p), "needs")
}

func TestScore(t *testing.T) {
	p, f := params(t)
	slow, fast := worker("a", 16*gb, gemma()), worker("b", 16*gb, gemma())
	slow.Speeds = map[string]Speed{"gemma3:4b": {Output: 3, Prompt: 40}}
	fast.Speeds = map[string]Speed{"gemma3:4b": {Output: 12, Prompt: 150}}
	want(t, Pick(job(f, "quiz"), []Worker{slow, fast}, now, p), "b", "gemma3:4b")

	// Same speed: the worker with the model in memory avoids the load time.
	hot := gemma()
	hot.LoadedBytes = 4 * gb
	want(t, Pick(job(f, "quiz"), []Worker{worker("a", 16*gb, gemma()), worker("b", 16*gb, hot)}, now, p), "b", "gemma3:4b")

	// Same worker: the better model wins unless it is much slower.
	want(t, Pick(job(f, "chat"), []Worker{worker("a", 16*gb, gemma(), llama())}, now, p), "a", "gemma3:4b")
}

func TestAvoidsWorkerThatFailedTheJob(t *testing.T) {
	p, f := params(t)
	bad, good := worker("bad", 16*gb, gemma()), worker("good", 16*gb, gemma())
	bad.Speeds = map[string]Speed{"gemma3:4b": {Output: 99, Prompt: 999}}
	j := job(f, "quiz")
	j.FailedOn = map[string]bool{"bad": true}
	want(t, Pick(j, []Worker{bad, good}, now, p), "good", "gemma3:4b")

	good.Running = 1
	if d := Pick(j, []Worker{bad, good}, now, p); d.Best != nil || !d.Waiting {
		t.Fatalf("should wait for the busy worker, got %+v", d)
	}
	want(t, Pick(j, []Worker{bad}, now, p), "bad", "gemma3:4b")
}

func TestCooldown(t *testing.T) {
	p, f := params(t)
	w := worker("a", 16*gb, gemma())
	w.CooldownUntil = now.Add(time.Second)
	d := Pick(job(f, "quiz"), []Worker{w}, now, p)
	wantNone(t, d, "paused")
	if !d.Waiting {
		t.Fatal("should be worth waiting for")
	}
	want(t, Pick(job(f, "quiz"), []Worker{w}, now.Add(time.Second), p), "a", "gemma3:4b")
}

func TestPullNeedsBothSides(t *testing.T) {
	p, f := params(t)
	w := worker("a", 16*gb)
	for _, c := range []struct{ server, agent, ok bool }{{false, false, false}, {true, false, false}, {false, true, false}, {true, true, true}} {
		p.AllowPull, w.AllowPull = c.server, c.agent
		d := Pick(job(f, "quiz"), []Worker{w}, now, p)
		if (d.Best != nil) != c.ok || (c.ok && (!d.Best.Pull || d.Best.Model != "gemma3:4b")) {
			t.Fatalf("%+v: %+v", c, d)
		}
	}
}

func TestEmbeddingModelsDoNotChat(t *testing.T) {
	p, f := params(t)
	e := protocol.Model{Name: "embeddinggemma:latest", SizeBytes: 600 * mb}
	wantNone(t, Pick(job(f, "chat"), []Worker{worker("a", 16*gb, e)}, now, p), "no installed model")
	j := Job{Kind: protocol.KindEmbed, Task: f.Tasks["embed"], PromptTokens: 1000}
	want(t, Pick(j, []Worker{worker("a", 16*gb, e, gemma())}, now, p), "a", "embeddinggemma:latest")
	e = protocol.Model{Name: "odd", Capabilities: []string{"embedding"}}
	if e.Can(protocol.KindChat) || !e.Can(protocol.KindEmbed) {
		t.Fatal("reported capabilities should win over the name")
	}
}
