// Package openai reads OpenAI-style requests and turns streamed chunks into a
// complete response. Unknown fields are passed through untouched.
package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Request is a chat or embeddings request body.
type Request struct {
	fields map[string]json.RawMessage
	Model  string
	Stream bool
	// IncludeUsage tells whether the client asked for the final usage chunk.
	IncludeUsage bool
	// MaxTokens is 0 when the client set no limit.
	MaxTokens int
	// PromptTokens is a rough estimate: four characters per token.
	PromptTokens int
}

func field[T any](m map[string]json.RawMessage, key string) (v T, err error) {
	raw, ok := m[key]
	if !ok || string(raw) == "null" {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("%q has the wrong type", key)
	}
	return v, nil
}

func parse(body []byte) (*Request, error) {
	r := &Request{}
	if err := json.Unmarshal(body, &r.fields); err != nil || r.fields == nil {
		return nil, errors.New("the request body must be a JSON object")
	}
	var err error
	r.Model, err = field[string](r.fields, "model")
	return r, err
}

// ParseChat checks a chat completion request.
func ParseChat(body []byte) (*Request, error) {
	r, err := parse(body)
	if err != nil {
		return nil, err
	}
	var errs [5]error
	r.Stream, errs[0] = field[bool](r.fields, "stream")
	opts, err := field[struct {
		IncludeUsage bool `json:"include_usage"`
	}](r.fields, "stream_options")
	errs[1], r.IncludeUsage = err, opts.IncludeUsage
	a, err := field[int](r.fields, "max_tokens")
	errs[2] = err
	b, err := field[int](r.fields, "max_completion_tokens")
	errs[3], r.MaxTokens = err, max(a, b)
	msgs, err := field[[]struct {
		Content json.RawMessage `json:"content"`
	}](r.fields, "messages")
	errs[4] = err
	if err := errors.Join(errs[:]...); err != nil {
		return nil, err
	}
	if len(msgs) == 0 {
		return nil, errors.New(`"messages" must hold at least one message`)
	}
	chars := 0
	for _, m := range msgs {
		chars += textLen(m.Content) + 16 // role and template
	}
	r.PromptTokens = chars/4 + 1
	return r, nil
}

// textLen counts text only, so an inline image does not look like a huge prompt.
func textLen(raw json.RawMessage) int {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return len(s)
	}
	var parts []struct {
		Text string `json:"text"`
	}
	n := 0
	if json.Unmarshal(raw, &parts) == nil {
		for _, p := range parts {
			n += len(p.Text)
		}
	}
	return n
}

// ParseEmbeddings checks an embeddings request.
func ParseEmbeddings(body []byte) (*Request, error) {
	r, err := parse(body)
	if err != nil {
		return nil, err
	}
	raw := r.fields["input"]
	var s string
	var list []json.RawMessage
	switch {
	case json.Unmarshal(raw, &s) == nil && s != "":
	case json.Unmarshal(raw, &list) == nil && len(list) > 0:
	default:
		return nil, errors.New(`"input" must be a non-empty string or list`)
	}
	r.PromptTokens = len(raw)/4 + 1
	return r, nil
}

// Has reports whether the client set a field.
func (r *Request) Has(key string) bool { _, ok := r.fields[key]; return ok }

// Body renders the request for a backend with some fields replaced.
func (r *Request) Body(set map[string]any) (json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(r.fields)+len(set))
	for k, v := range r.fields {
		out[k] = v
	}
	for k, v := range set {
		if v == nil {
			delete(out, k)
			continue
		}
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		out[k] = b
	}
	return json.Marshal(out)
}

// ChatBody renders a chat request that always streams and always reports usage.
func (r *Request) ChatBody(model string, extra map[string]any) (json.RawMessage, error) {
	set := map[string]any{"model": model, "stream": true, "stream_options": map[string]bool{"include_usage": true}}
	for k, v := range extra {
		set[k] = v
	}
	return r.Body(set)
}

// Usage is the token count of a response.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type toolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chunk struct {
	ID      string          `json:"id"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Error   json.RawMessage `json:"error"`
	Usage   *Usage          `json:"usage"`
	Choices []struct {
		Index        int                        `json:"index"`
		Delta        map[string]json.RawMessage `json:"delta"`
		FinishReason *string                    `json:"finish_reason"`
	} `json:"choices"`
}

type choice struct {
	text   map[string]*strings.Builder // content, reasoning and similar text fields
	tools  []toolCall
	finish string
}

// Assembler collects the chunks of one chat stream.
type Assembler struct {
	id, model string
	created   int64
	usage     *Usage
	choices   map[int]*choice
}

// Info describes one chunk.
type Info struct {
	// Output is true when the chunk carries generated content.
	Output bool
	// UsageOnly is true for the final chunk that only reports token counts.
	UsageOnly bool
}

// Add consumes one chunk. It fails if the chunk is malformed or reports an error.
func (a *Assembler) Add(raw json.RawMessage) (Info, error) {
	var c chunk
	if err := json.Unmarshal(raw, &c); err != nil {
		return Info{}, fmt.Errorf("malformed stream chunk: %w", err)
	}
	if len(c.Error) > 0 && string(c.Error) != "null" {
		return Info{}, errors.New(ErrorMessage(raw))
	}
	if a.choices == nil {
		a.choices = map[int]*choice{}
	}
	if a.id == "" {
		a.id, a.created, a.model = c.ID, c.Created, c.Model
	}
	if c.Usage != nil {
		a.usage = c.Usage
	}
	info := Info{UsageOnly: len(c.Choices) == 0 && c.Usage != nil}
	for _, in := range c.Choices {
		ch := a.choices[in.Index]
		if ch == nil {
			ch = &choice{text: map[string]*strings.Builder{}}
			a.choices[in.Index] = ch
		}
		if in.FinishReason != nil {
			ch.finish = *in.FinishReason
		}
		for k, v := range in.Delta {
			if k == "role" {
				continue
			}
			if k == "tool_calls" {
				var calls []toolCall
				if err := json.Unmarshal(v, &calls); err != nil {
					return info, fmt.Errorf("malformed tool call: %w", err)
				}
				for _, t := range calls {
					info.Output = true
					ch.merge(t)
				}
				continue
			}
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				info.Output = true
				if ch.text[k] == nil {
					ch.text[k] = &strings.Builder{}
				}
				ch.text[k].WriteString(s)
			}
		}
	}
	return info, nil
}

func (c *choice) merge(t toolCall) {
	for i := range c.tools {
		have := &c.tools[i]
		if t.Index != nil && have.Index != nil && *have.Index == *t.Index && (t.ID == "" || t.ID == have.ID) {
			have.Function.Arguments += t.Function.Arguments
			return
		}
	}
	c.tools = append(c.tools, t)
}

// Text returns the content of the first choice.
func (a *Assembler) Text() string {
	if c := a.choices[0]; c != nil && c.text["content"] != nil {
		return c.text["content"].String()
	}
	return ""
}

// SetText replaces the content of the first choice, for cleaned-up output.
func (a *Assembler) SetText(s string) {
	if c := a.choices[0]; c != nil {
		b := &strings.Builder{}
		b.WriteString(s)
		c.text["content"] = b
	}
}

// Finished reports whether the model ended its answer. A stream that just stops is incomplete.
func (a *Assembler) Finished() bool {
	for _, c := range a.choices {
		if c.finish == "" {
			return false
		}
	}
	return len(a.choices) > 0
}

// HasToolCalls reports whether the first choice asks for a tool.
func (a *Assembler) HasToolCalls() bool { return a.choices[0] != nil && len(a.choices[0].tools) > 0 }

// Usage returns the token counts, or zeros if none were reported.
func (a *Assembler) Usage() Usage {
	if a.usage == nil {
		return Usage{}
	}
	return *a.usage
}

// Response renders a chat.completion object.
func (a *Assembler) Response() json.RawMessage {
	idx := make([]int, 0, len(a.choices))
	for i := range a.choices {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	choices := make([]map[string]any, 0, len(idx))
	for _, i := range idx {
		c := a.choices[i]
		msg := map[string]any{"role": "assistant", "content": nil}
		for k, b := range c.text {
			msg[k] = b.String()
		}
		if len(c.tools) > 0 {
			calls := make([]toolCall, len(c.tools))
			for i, t := range c.tools {
				t.Index = nil
				calls[i] = t
			}
			msg["tool_calls"] = calls
		} else if msg["content"] == nil {
			msg["content"] = ""
		}
		choices = append(choices, map[string]any{"index": i, "message": msg, "finish_reason": c.finish})
	}
	out, err := json.Marshal(map[string]any{"id": a.id, "object": "chat.completion", "created": a.created,
		"model": a.model, "choices": choices, "usage": a.Usage()})
	if err != nil { // only strings and numbers above, so this cannot happen
		panic(err)
	}
	return out
}

// ErrorMessage extracts the text of an OpenAI or Ollama error body.
func ErrorMessage(body []byte) string {
	var v struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &v) == nil && len(v.Error) > 0 {
		var s string
		if json.Unmarshal(v.Error, &s) == nil {
			return s
		}
		var o struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(v.Error, &o) == nil && o.Message != "" {
			return o.Message
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 300 {
		s = strings.ToValidUTF8(s[:300], "") + "..."
	}
	return s
}
