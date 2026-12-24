package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseChat(t *testing.T) {
	r, err := ParseChat([]byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("a", 400) + `"}],
		"max_tokens":50,"stream":true,"stream_options":{"include_usage":true},"custom":{"x":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Stream || !r.IncludeUsage || r.MaxTokens != 50 || r.PromptTokens < 100 || r.PromptTokens > 110 {
		t.Fatalf("%+v", r)
	}
	b, err := r.ChatBody("other", nil)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["model"] != "other" || m["custom"] == nil {
		t.Fatalf("%s", b)
	}
	for _, bad := range []string{``, `[]`, `null`, `{}`, `{"messages":[]}`, `{"messages":"x"}`,
		`{"messages":[{"content":"a"}],"stream":"yes"}`, `{"messages":[{"content":"a"}],"model":4}`} {
		if _, err := ParseChat([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestImageIsNotCountedAsText(t *testing.T) {
	img := strings.Repeat("A", 100_000)
	r, err := ParseChat([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"` + img + `"}}]}]}`))
	if err != nil || r.PromptTokens > 50 {
		t.Fatal(r, err)
	}
}

func TestParseEmbeddings(t *testing.T) {
	for in, ok := range map[string]bool{
		`{"input":"a"}`: true, `{"input":["a","b"]}`: true, `{"input":[1,2]}`: true,
		`{"input":""}`: false, `{"input":[]}`: false, `{}`: false, `{"input":null}`: false,
	} {
		if _, err := ParseEmbeddings([]byte(in)); (err == nil) != ok {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func add(t *testing.T, a *Assembler, s string) Info {
	t.Helper()
	i, err := a.Add(json.RawMessage(s))
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func TestAssemble(t *testing.T) {
	var a Assembler
	if i := add(t, &a, `{"id":"c1","created":5,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`); i.Output {
		t.Fatal("an empty role chunk is not output")
	}
	add(t, &a, `{"id":"c1","choices":[{"index":0,"delta":{"reasoning":"hm"}}]}`)
	if i := add(t, &a, `{"id":"c1","choices":[{"index":0,"delta":{"content":"Hel"}}]}`); !i.Output {
		t.Fatal("content is output")
	}
	add(t, &a, `{"id":"c1","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`)
	if a.Finished() {
		t.Fatal("not finished yet")
	}
	add(t, &a, `{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	if i := add(t, &a, `{"id":"c1","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`); !i.UsageOnly {
		t.Fatal("usage chunk not recognised")
	}
	if !a.Finished() || a.Text() != "Hello" {
		t.Fatal(a.Text())
	}
	var r struct {
		ID, Object string
		Choices    []struct {
			Message      struct{ Role, Content, Reasoning string }
			FinishReason string `json:"finish_reason"`
		}
		Usage Usage
	}
	if err := json.Unmarshal(a.Response(), &r); err != nil {
		t.Fatal(err)
	}
	if r.ID != "c1" || r.Object != "chat.completion" || r.Choices[0].Message.Content != "Hello" ||
		r.Choices[0].Message.Reasoning != "hm" || r.Choices[0].FinishReason != "stop" || r.Usage.TotalTokens != 5 {
		t.Fatalf("%+v", r)
	}
}

func TestToolCalls(t *testing.T) {
	var a Assembler
	add(t, &a, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"t1","type":"function","function":{"name":"f","arguments":"{\"a\""}}]}}]}`)
	add(t, &a, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":":1}"}}]}}]}`)
	add(t, &a, `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"t2","type":"function","function":{"name":"g","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
	s := string(a.Response())
	if !a.HasToolCalls() || !strings.Contains(s, `"arguments":"{\"a\":1}"`) || !strings.Contains(s, `"id":"t2"`) || !strings.Contains(s, `"content":null`) {
		t.Fatal(s)
	}
}

func TestStreamError(t *testing.T) {
	var a Assembler
	if _, err := a.Add(json.RawMessage(`{"error":{"message":"out of memory"}}`)); err == nil || err.Error() != "out of memory" {
		t.Fatal(err)
	}
}

func TestStreamCutOff(t *testing.T) {
	err := ReadSSE(strings.NewReader("data: {}\n\n"), func(json.RawMessage) error { return nil })
	if err == nil {
		t.Fatal("a stream without [DONE] must be an error")
	}
}
