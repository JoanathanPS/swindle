package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/JoanathanPS/swindle/internal/fake"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

func TestOnlyLoopback(t *testing.T) {
	for u, ok := range map[string]bool{
		DefaultURL: true, "http://localhost:11434": true, "http://[::1]:11434": true, "http://127.9.9.9:1": true,
		"http://192.168.1.5:11434": false, "http://0.0.0.0:11434": false, "http://ollama.lan:11434": false,
		"http://127.0.0.1.evil.com": false, "ftp://127.0.0.1": false, "": false,
	} {
		if _, err := New(u, false); (err == nil) != ok {
			t.Errorf("%q: %v", u, err)
		}
	}
	if _, err := New("http://192.168.1.5:11434", true); err != nil {
		t.Error(err)
	}
}

func TestClient(t *testing.T) {
	f := &fake.Ollama{Models: []protocol.Model{{Name: "llama3.2:3b", SizeBytes: 10}, {Name: "embeddinggemma:latest", SizeBytes: 5}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, err := New(srv.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	n := 0
	if err := c.Chat(ctx, json.RawMessage(`{"model":"llama3.2:3b","stream":true,"messages":[{"role":"user","content":"a b"}]}`),
		func(json.RawMessage) error { n++; return nil }); err != nil || n < 3 {
		t.Fatal(n, err)
	}
	ms, err := c.Models(ctx)
	if err != nil || len(ms) != 2 || ms[0].LoadedBytes == 0 || ms[1].LoadedBytes != 0 || !ms[1].Can(protocol.KindEmbed) {
		t.Fatalf("%+v %v", ms, err)
	}
	if err := c.Unload(ctx, "llama3.2:3b"); err != nil || len(f.Loaded()) != 0 {
		t.Fatal(f.Loaded(), err)
	}
	err = c.Chat(ctx, json.RawMessage(`{"model":"nope","messages":[]}`), nil)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusNotFound || !strings.Contains(se.Message, "nope") {
		t.Fatal(err)
	}
}

func TestExposed(t *testing.T) {
	serve := func(addr string) *Client {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Skip(err)
		}
		s := &http.Server{Handler: &fake.Ollama{}}
		go func() { _ = s.Serve(l) }()
		t.Cleanup(func() { _ = s.Close() })
		_, port, _ := net.SplitHostPort(l.Addr().String())
		c, err := New("http://127.0.0.1:"+port, false)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if a := serve("127.0.0.1:0").Exposed(context.Background()); a != "" {
		t.Fatal("false alarm", a)
	}
	if runtime.GOOS == "windows" {
		return // listening on every address would open a firewall prompt
	}
	if a := serve("0.0.0.0:0").Exposed(context.Background()); a == "" {
		t.Fatal("an exposed Ollama was not noticed")
	}
}
