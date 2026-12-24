// Package fake provides stand-ins for tests and demos: an Ollama server that needs
// no model and no RAM, and a worker whose behaviour can be scripted.
package fake

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/JoanathanPS/swindle/internal/protocol"
)

// Ollama imitates the parts of Ollama's API that workpool uses.
type Ollama struct {
	Models     []protocol.Model
	LoadDelay  time.Duration
	TokenDelay time.Duration
	// Reply overrides the generated answer. Returning ok=false makes the request fail.
	Reply func(req ChatRequest) (text string, ok bool)
	// Mangle reports whether to spoil the next answer.
	Mangle func() bool

	mu     sync.Mutex
	loaded map[string]bool
	chats  int
}

// ChatRequest is the part of a chat request the fake looks at.
type ChatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	} `json:"messages"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ResponseFormat struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema map[string]any `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

// Last returns the text of the last message.
func (r ChatRequest) Last() string {
	if len(r.Messages) == 0 {
		return ""
	}
	return fmt.Sprint(r.Messages[len(r.Messages)-1].Content)
}

// Chats returns how many chat requests arrived.
func (o *Ollama) Chats() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.chats
}

// Loaded returns the names of the models in memory.
func (o *Ollama) Loaded() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for m, ok := range o.loaded {
		if ok {
			out = append(out, m)
		}
	}
	return out
}

func (o *Ollama) find(name string) *protocol.Model {
	for i := range o.Models {
		if o.Models[i].Name == name || o.Models[i].Name == name+":latest" {
			return &o.Models[i]
		}
	}
	return nil
}

func (o *Ollama) setLoaded(name string, v bool) (was bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.loaded == nil {
		o.loaded = map[string]bool{}
	}
	was, o.loaded[name] = o.loaded[name], v
	return was
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"error": map[string]string{"message": msg}})
}

func (o *Ollama) list(onlyLoaded bool) any {
	type row struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		Digest string `json:"digest"`
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	rows := []row{}
	for _, m := range o.Models {
		if !onlyLoaded || o.loaded[m.Name] {
			rows = append(rows, row{m.Name, m.SizeBytes, m.Name})
		}
	}
	return map[string]any{"models": rows}
}

// ServeHTTP implements http.Handler.
func (o *Ollama) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model     string `json:"model"`
		KeepAlive *int   `json:"keep_alive"`
	}
	decode := func(v any) bool {
		if err := json.NewDecoder(r.Body).Decode(v); err != nil {
			fail(w, 400, err.Error())
			return false
		}
		return true
	}
	switch r.URL.Path {
	case "/api/version":
		reply(w, 200, map[string]string{"version": "0.0.0-fake"})
	case "/api/tags":
		reply(w, 200, o.list(false))
	case "/api/ps":
		reply(w, 200, o.list(true))
	case "/api/show":
		if decode(&body) {
			caps := []string{"completion"}
			if m := o.find(body.Model); m != nil && m.Can(protocol.KindEmbed) {
				caps = []string{"embedding"}
			}
			reply(w, 200, map[string]any{"capabilities": caps})
		}
	case "/api/generate", "/api/embed":
		if decode(&body) {
			if m := o.find(body.Model); m != nil && body.KeepAlive != nil && *body.KeepAlive == 0 {
				o.setLoaded(m.Name, false)
			}
			reply(w, 200, map[string]any{"done": true})
		}
	case "/v1/chat/completions":
		var req ChatRequest
		if decode(&req) {
			o.chat(w, r, req)
		}
	case "/v1/embeddings":
		o.embed(w, r)
	default:
		fail(w, 404, "not found")
	}
}

func (o *Ollama) load(w http.ResponseWriter, r *http.Request, name string) *protocol.Model {
	m := o.find(name)
	if m == nil {
		fail(w, 404, fmt.Sprintf("model %q not found", name))
		return nil
	}
	if !o.setLoaded(m.Name, true) {
		sleep(r, o.LoadDelay)
	}
	return m
}

func sleep(r *http.Request, d time.Duration) {
	select {
	case <-r.Context().Done():
	case <-time.After(d):
	}
}

func (o *Ollama) chat(w http.ResponseWriter, r *http.Request, req ChatRequest) {
	o.mu.Lock()
	o.chats++
	id := fmt.Sprintf("chatcmpl-%d", o.chats)
	o.mu.Unlock()
	if o.load(w, r, req.Model) == nil {
		return
	}
	text, ok := "", true
	switch {
	case o.Reply != nil:
		text, ok = o.Reply(req)
	case req.ResponseFormat.Type == "json_schema":
		b, _ := json.Marshal(example(req.ResponseFormat.JSONSchema.Schema))
		text = string(b)
	default:
		text = "This is a fake answer to: " + req.Last()
	}
	if o.Mangle != nil && o.Mangle() {
		text = `[{"question": "cut off in the mid`
	}
	if !ok {
		fail(w, 500, "the fake model failed")
		return
	}
	words := strings.SplitAfter(text, " ")
	usage := map[string]int{"prompt_tokens": len(req.Last())/4 + 1, "completion_tokens": len(words), "total_tokens": len(req.Last())/4 + 1 + len(words)}
	now := time.Now().Unix()
	if !req.Stream {
		sleep(r, time.Duration(len(words))*o.TokenDelay)
		reply(w, 200, map[string]any{"id": id, "object": "chat.completion", "created": now, "model": req.Model, "usage": usage,
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": text}}}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(choices []any, u any) {
		b, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": now, "model": req.Model, "choices": choices, "usage": u})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		_ = http.NewResponseController(w).Flush()
	}
	for _, word := range words {
		sleep(r, o.TokenDelay)
		if r.Context().Err() != nil {
			return
		}
		send([]any{map[string]any{"index": 0, "delta": map[string]string{"role": "assistant", "content": word}, "finish_reason": nil}}, nil)
	}
	send([]any{map[string]any{"index": 0, "delta": map[string]string{}, "finish_reason": "stop"}}, nil)
	if req.StreamOptions.IncludeUsage {
		send([]any{}, usage)
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

// example builds a value that satisfies a simple JSON schema.
func example(s map[string]any) any {
	if e, ok := s["enum"].([]any); ok && len(e) > 0 {
		return e[0]
	}
	switch s["type"] {
	case "array":
		n := 1
		if v, ok := s["minItems"].(float64); ok {
			n = int(v)
		}
		item, _ := s["items"].(map[string]any)
		out := make([]any, n)
		for i := range out {
			out[i] = example(item)
		}
		return out
	case "object":
		out := map[string]any{}
		props, _ := s["properties"].(map[string]any)
		for k, v := range props {
			p, _ := v.(map[string]any)
			out[k] = example(p)
		}
		return out
	case "integer", "number":
		return 1
	case "boolean":
		return true
	default:
		return fmt.Sprintf("fake text %d", rand.IntN(1_000_000))
	}
}

func (o *Ollama) embed(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model          string `json:"model"`
		Input          any    `json:"input"`
		EncodingFormat string `json:"encoding_format"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if o.load(w, r, req.Model) == nil {
		return
	}
	inputs, ok := req.Input.([]any)
	if !ok {
		inputs = []any{req.Input}
	}
	data := make([]any, len(inputs))
	tokens := 0
	for i, in := range inputs {
		sleep(r, o.TokenDelay)
		text := fmt.Sprint(in)
		tokens += len(text)/4 + 1
		var v any = Vector(text)
		if req.EncodingFormat == "base64" {
			buf := make([]byte, 0, 768*4)
			for _, f := range Vector(text) {
				buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(f))
			}
			v = base64.StdEncoding.EncodeToString(buf)
		}
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": v}
	}
	reply(w, 200, map[string]any{"object": "list", "model": req.Model, "data": data, "usage": map[string]int{"prompt_tokens": tokens, "total_tokens": tokens}})
}

// Vector returns a unit vector with 768 numbers that depends only on the words in
// text, so texts that share words are close to each other.
func Vector(text string) []float32 {
	v := make([]float64, 768)
	for _, word := range strings.Fields(strings.ToLower(text)) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(strings.Trim(word, ".,?!")))
		r := rand.New(rand.NewPCG(h.Sum64(), 1))
		for i := range v {
			v[i] += r.NormFloat64()
		}
	}
	sum := 1e-12
	for _, x := range v {
		sum += x * x
	}
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(x / math.Sqrt(sum))
	}
	return out
}
