package policy

import "testing"

func TestDefaultPolicy(t *testing.T) {
	f, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		task, model string
		ok          bool
	}{
		{"flashcards", "gemma3:4b", true},
		{"flashcards", "llama3.2:3b", false},
		{"flashcards", "mystery:7b", false},
		{"quiz", "gemma3:4b", true},
		{"embed", "embeddinggemma:latest", true},
		{"embed", "gemma3:4b", false},
		{"code", "gemma3:4b", false},
		{"other", "mystery:7b", true},
		{"other", "qwen3:4b", false},
	} {
		if _, ok := f.Tasks[c.task].PassRate(c.model); ok != c.ok {
			t.Errorf("%s with %s: got %v", c.task, c.model, ok)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for _, s := range []string{
		"tasks: {}",
		"tasks: {other: {}}",
		"tasks: {other: {models: {a: 1.5}}}",
		"tasks: {other: {modles: {a: 1}}}",
		"tasks: {other: {models: {a: 1}}, x: {cloud_only: true, no_cloud: true}}",
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	if _, err := Parse([]byte(`{"tasks":{"other":{"models":{"*":0.5}}}}`)); err != nil {
		t.Errorf("JSON should work: %v", err)
	}
}

func TestCanonical(t *testing.T) {
	for in, want := range map[string]string{
		"gemma3": "gemma3:latest", "gemma3:4b": "gemma3:4b", "host:80/a/b": "host:80/a/b:latest", "": "",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
