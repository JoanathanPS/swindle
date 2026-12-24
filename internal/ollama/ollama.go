// Package ollama talks to the Ollama server on this machine.
package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/JoanathanPS/swindle/internal/openai"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

// DefaultURL is where Ollama listens unless told otherwise.
const DefaultURL = "http://127.0.0.1:11434"

// StatusError is a non-200 answer from Ollama.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return fmt.Sprintf("Ollama: %s (HTTP %d)", e.Message, e.Status) }

// Client is safe for concurrent use.
type Client struct {
	base *url.URL
	http *http.Client

	mu   sync.Mutex
	caps map[string][]string // by model digest
}

// New returns a client. Unless unsafe is set, only a loopback address is accepted.
func New(raw string, unsafe bool) (*Client, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid Ollama URL %q", raw)
	}
	if ip := net.ParseIP(u.Hostname()); !unsafe && (ip == nil || !ip.IsLoopback()) && u.Hostname() != "localhost" {
		return nil, fmt.Errorf("the Ollama URL %q is not on this machine; Ollama has no password, so keep it on 127.0.0.1", raw)
	}
	return &Client{base: u, caps: map[string][]string{}, http: &http.Client{
		// No proxy: this traffic must not leave the machine. No redirects for the same reason.
		Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, MaxIdleConnsPerHost: 4},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, ok := body.(json.RawMessage)
		if !ok {
			var err error
			if b, err = json.Marshal(body); err != nil {
				return nil, err
			}
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(path).String(), r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return nil, &StatusError{res.StatusCode, openai.ErrorMessage(b)}
	}
	return res, nil
}

func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	res, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

type listed struct {
	Models []struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		Digest string `json:"digest"`
	} `json:"models"`
}

// Models lists the installed models and how much memory each one holds now.
func (c *Client) Models(ctx context.Context) ([]protocol.Model, error) {
	var tags, ps listed
	if err := c.call(ctx, http.MethodGet, "/api/tags", nil, &tags); err != nil {
		return nil, err
	}
	if err := c.call(ctx, http.MethodGet, "/api/ps", nil, &ps); err != nil {
		return nil, err
	}
	loaded := map[string]int64{}
	for _, m := range ps.Models {
		loaded[m.Name] = max(m.Size, 1)
	}
	out := make([]protocol.Model, 0, len(tags.Models))
	for _, m := range tags.Models {
		out = append(out, protocol.Model{Name: m.Name, SizeBytes: m.Size, LoadedBytes: loaded[m.Name], Capabilities: c.capabilities(ctx, m.Name, m.Digest)})
	}
	return out, nil
}

func (c *Client) capabilities(ctx context.Context, model, digest string) []string {
	c.mu.Lock()
	caps, ok := c.caps[digest]
	c.mu.Unlock()
	if ok {
		return caps
	}
	var info struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/show", map[string]string{"model": model}, &info); err != nil {
		return nil
	}
	c.mu.Lock()
	c.caps[digest] = info.Capabilities
	c.mu.Unlock()
	return info.Capabilities
}

// Chat streams a chat completion. onChunk receives each raw OpenAI chunk.
func (c *Client) Chat(ctx context.Context, body json.RawMessage, onChunk func(json.RawMessage) error) error {
	res, err := c.do(ctx, http.MethodPost, "/v1/chat/completions", body)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	return openai.ReadSSE(res.Body, onChunk)
}

// Embed runs an embeddings request and returns the raw response.
func (c *Client) Embed(ctx context.Context, body json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	return out, c.call(ctx, http.MethodPost, "/v1/embeddings", body, &out)
}

// Unload drops a model from memory and waits until it is gone.
func (c *Client) Unload(ctx context.Context, model string) error {
	body := map[string]any{"model": model, "keep_alive": 0}
	if err := c.call(ctx, http.MethodPost, "/api/generate", body, nil); err != nil {
		// Embedding models only accept the embed endpoint.
		body["input"] = []string{}
		if err := c.call(ctx, http.MethodPost, "/api/embed", body, nil); err != nil {
			return err
		}
	}
	for {
		var ps listed
		if err := c.call(ctx, http.MethodGet, "/api/ps", nil, &ps); err != nil {
			return err
		}
		gone := true
		for _, m := range ps.Models {
			gone = gone && m.Name != model
		}
		if gone {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// Pull downloads a model. onProgress is called for every status line.
func (c *Client) Pull(ctx context.Context, model string, onProgress func()) error {
	res, err := c.do(ctx, http.MethodPost, "/api/pull", map[string]any{"model": model, "stream": true})
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	d := json.NewDecoder(res.Body)
	for {
		var line struct{ Status, Error string }
		if err := d.Decode(&line); err != nil {
			return fmt.Errorf("download of %s ended early: %w", model, err)
		}
		if line.Error != "" {
			return errors.New(line.Error)
		}
		if line.Status == "success" {
			return nil
		}
		onProgress()
	}
}

// Exposed returns an address on which Ollama answers other machines, or "".
func (c *Client) Exposed(ctx context.Context) string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	port := c.base.Port()
	if port == "" {
		port = "80"
	}
	var wg sync.WaitGroup
	found := make(chan string, len(addrs))
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() {
			continue
		}
		host := net.JoinHostPort(ipn.IP.String(), port)
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/api/version", nil)
			if err != nil {
				return
			}
			res, err := c.http.Do(req)
			if err != nil {
				return
			}
			defer func() { _ = res.Body.Close() }()
			b, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
			if res.StatusCode == http.StatusOK && strings.Contains(string(b), `"version"`) {
				found <- host
			}
		})
	}
	wg.Wait()
	select {
	case h := <-found:
		return h
	default:
		return ""
	}
}
