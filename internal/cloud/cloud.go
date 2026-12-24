// Package cloud sends chat requests to free cloud tiers through their
// OpenAI-compatible endpoints. Nothing here runs unless a key is configured.
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/JoanathanPS/swindle/internal/openai"
)

// Provider is one cloud service with one configured model.
type Provider struct {
	Name       string
	BaseURL    string
	Key        string
	Model      string
	DailyLimit int // requests per UTC day
	// FirstToken limits how long to wait before output starts.
	FirstToken time.Duration
	Client     *http.Client
}

// ID is the model name clients see, such as "groq/openai/gpt-oss-20b".
func (p *Provider) ID() string { return p.Name + "/" + p.Model }

// Error is a failed call.
type Error struct {
	Status     int // 0 when there was no HTTP answer
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return e.Message
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

// RateLimited reports whether the provider asked us to slow down.
func (e *Error) RateLimited() bool { return e.Status == http.StatusTooManyRequests }

type preset struct{ url, model, limit string }

// Defaults are deliberately low. Published free limits change often and differ per
// account, so the owner should raise them after checking the provider's dashboard.
var presets = []struct {
	name string
	preset
}{
	{"groq", preset{"https://api.groq.com/openai/v1", "openai/gpt-oss-20b", "100"}},
	{"gemini", preset{"https://generativelanguage.googleapis.com/v1beta/openai", "gemini-3.8-flash", "20"}},
}

// FromEnv builds the providers whose key is set. The variables have a WORKPOOL_
// prefix so that a key meant for another program never turns the cloud on by accident.
func FromEnv(getenv func(string) string) ([]*Provider, error) {
	var out []*Provider
	for _, d := range presets {
		prefix := "WORKPOOL_" + strings.ToUpper(d.name) + "_"
		key := strings.TrimSpace(getenv(prefix + "API_KEY"))
		if key == "" {
			continue
		}
		get := func(name, def string) string {
			if v := strings.TrimSpace(getenv(prefix + name)); v != "" {
				return v
			}
			return def
		}
		limit, err := strconv.Atoi(get("DAILY_REQUESTS", d.limit))
		if err != nil || limit < 0 {
			return nil, fmt.Errorf("%sDAILY_REQUESTS must be a whole number, 0 or more", prefix)
		}
		out = append(out, &Provider{Name: d.name, BaseURL: strings.TrimRight(get("BASE_URL", d.url), "/"), Key: key,
			Model: get("MODEL", d.model), DailyLimit: limit, FirstToken: 30 * time.Second})
	}
	return out, nil
}

// Only these fields are forwarded. Cloud endpoints reject fields they do not know,
// such as Ollama's "options".
var forwarded = []string{"messages", "temperature", "top_p", "max_tokens", "max_completion_tokens", "stop",
	"tools", "tool_choice", "response_format", "reasoning_effort"}

// Body renders the request for this provider.
func (p *Provider) Body(r *openai.Request) (json.RawMessage, error) {
	all, err := r.ChatBody(p.Model, nil)
	if err != nil {
		return nil, err
	}
	var in map[string]json.RawMessage
	if err := json.Unmarshal(all, &in); err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	for _, k := range append([]string{"model", "stream", "stream_options"}, forwarded...) {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	return json.Marshal(out)
}

var errSlow = errors.New("no answer in time")

// Chat streams a completion.
func (p *Provider) Chat(ctx context.Context, body json.RawMessage, onChunk func(json.RawMessage) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(p.FirstToken, func() { cancel(errSlow) })
	defer timer.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.Key)
	client := p.Client
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(context.Cause(ctx), errSlow) {
			err = errSlow
		}
		return &Error{Message: p.Name + ": " + err.Error()}
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
		e := &Error{Status: res.StatusCode, Message: p.Name + ": " + openai.ErrorMessage(b)}
		if s, err := strconv.ParseFloat(res.Header.Get("Retry-After"), 64); err == nil && s > 0 {
			e.RetryAfter = time.Duration(s * float64(time.Second))
		}
		return e
	}
	err = openai.ReadSSE(res.Body, func(c json.RawMessage) error {
		timer.Stop()
		return onChunk(c)
	})
	if err != nil {
		if errors.Is(context.Cause(ctx), errSlow) {
			err = errSlow
		}
		return &Error{Message: p.Name + ": " + err.Error()}
	}
	return nil
}
