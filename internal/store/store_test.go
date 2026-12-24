package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sub", "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestReopenKeepsData(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(p)
	must(t, err)
	must(t, s.SetSetting("a", "1"))
	must(t, s.Close())
	s, err = Open(p)
	must(t, err)
	defer func() { _ = s.Close() }()
	if v, _ := s.Setting("a"); v != "1" {
		t.Fatalf("got %q", v)
	}
}

func TestJoinTokenIsSingleUse(t *testing.T) {
	s := open(t)
	tok, err := s.CreateJoinToken(time.Hour)
	must(t, err)
	w, cred, err := s.Join(tok, Worker{Name: "a"})
	must(t, err)
	if got, err := s.WorkerByCredential(cred); err != nil || got.ID != w.ID {
		t.Fatal(got, err)
	}
	if _, _, err := s.Join(tok, Worker{Name: "b"}); !errors.Is(err, ErrNotFound) {
		t.Fatal("token was accepted twice", err)
	}
	old, err := s.CreateJoinToken(-time.Second)
	must(t, err)
	if _, _, err := s.Join(old, Worker{Name: "c"}); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired token was accepted", err)
	}
	must(t, s.RevokeWorker(w.ID))
	if _, err := s.WorkerByCredential(cred); !errors.Is(err, ErrNotFound) {
		t.Fatal("revoked worker was accepted", err)
	}
}

func TestAPIKeyLifecycle(t *testing.T) {
	s := open(t)
	k, plain, err := s.CreateAPIKey("app")
	must(t, err)
	if got, err := s.APIKeyByPlain(plain); err != nil || got.ID != k.ID {
		t.Fatal(got, err)
	}
	var stored string
	must(t, s.db.QueryRow("SELECT key_hash FROM api_keys").Scan(&stored))
	if stored == plain {
		t.Fatal("key stored in plain text")
	}
	must(t, s.RevokeAPIKey(k.ID))
	if _, err := s.APIKeyByPlain(plain); !errors.Is(err, ErrNotFound) {
		t.Fatal("revoked key was accepted", err)
	}
}

func TestCloudQuota(t *testing.T) {
	s := open(t)
	for i := range 5 {
		ok, err := s.ReserveCloud("2026-01-01", "groq", 3)
		must(t, err)
		if ok != (i < 3) {
			t.Fatalf("request %d: %v", i, ok)
		}
	}
	if ok, _ := s.ReserveCloud("2026-01-02", "groq", 3); !ok {
		t.Fatal("a new day should reset the cap")
	}
	if ok, _ := s.ReserveCloud("2026-01-02", "gemini", 0); ok {
		t.Fatal("a cap of 0 means never")
	}
}

func TestFinishedJobNeverChanges(t *testing.T) {
	s := open(t)
	j := Job{ID: "j", APIKeyID: "k", Status: Queued, CreatedAt: 1}
	must(t, s.InsertJob(j))
	j.Status, j.Result = Succeeded, "first"
	must(t, s.UpdateJob(j))
	j.Result = "second"
	if err := s.UpdateJob(j); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	got, err := s.JobByID("j", "k")
	must(t, err)
	if got.Result != "first" {
		t.Fatal(got.Result)
	}
	if _, err := s.JobByID("j", "someone else"); !errors.Is(err, ErrNotFound) {
		t.Fatal("another key can read the job")
	}
}

func TestRecover(t *testing.T) {
	s := open(t)
	for _, j := range []Job{
		{ID: "live", Live: true, Status: Running, CreatedAt: 1},
		{ID: "b", Status: Queued, CreatedAt: 3, Request: "{}"},
		{ID: "a", Status: Running, CreatedAt: 2, Request: "{}"},
		{ID: "done", Status: Succeeded, CreatedAt: 1},
	} {
		must(t, s.InsertJob(j))
	}
	must(t, s.SaveAttempt(Attempt{ID: "x", JobID: "a", Status: Running, Counted: true}))
	jobs, err := s.Recover()
	must(t, err)
	if len(jobs) != 2 || jobs[0].ID != "a" || jobs[1].ID != "b" || jobs[0].Status != Queued {
		t.Fatalf("%+v", jobs)
	}
	at, err := s.Attempts("a")
	must(t, err)
	if at[0].Counted || at[0].Status != Failed {
		t.Fatalf("%+v", at)
	}
	if l, _ := s.JobByID("live", ""); l.Status != Failed {
		t.Fatal(l.Status)
	}
}

func TestListHidesContentAndExpiry(t *testing.T) {
	s := open(t)
	must(t, s.InsertJob(Job{ID: "a", APIKeyID: "k", Status: Queued, CreatedAt: 1, Request: "SECRET", Expect: "{}"}))
	must(t, s.UpdateJob(Job{ID: "a", Status: Succeeded, Result: "SECRET", FinishedAt: 5}))
	l, err := s.Jobs(JobFilter{APIKeyID: "k", Status: Succeeded, Limit: 10})
	must(t, err)
	if len(l) != 1 || l[0].Request != "" || l[0].Result != "" {
		t.Fatalf("%+v", l)
	}
	n, err := s.ExpireResults(10)
	must(t, err)
	if j, _ := s.JobByID("a", ""); n != 1 || j.Result != "" || j.Status != Succeeded {
		t.Fatalf("%d %+v", n, j)
	}
}
