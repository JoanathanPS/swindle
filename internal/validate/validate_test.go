package validate

import (
	"encoding/json"
	"testing"
)

var cards = json.RawMessage(`{"type":"array","minItems":1,"items":{"type":"object",
 "required":["question","answer"],"additionalProperties":false,
 "properties":{"question":{"type":"string"},"answer":{"type":"string"}}}}`)

func TestOutput(t *testing.T) {
	good := `[{"question":"q","answer":"a"}]`
	js := &Expect{Format: JSON, Schema: cards}
	for _, c := range []struct {
		name string
		e    *Expect
		in   string
		want string
		ok   bool
	}{
		{"nil contract accepts text", nil, "hello", "hello", true},
		{"empty text is never a result", nil, "  \n", "", false},
		{"valid", js, good, good, true},
		{"fenced", js, "```json\n" + good + "\n```", good, true},
		{"text around fence", js, "Here:\n```json\n" + good + "\n```", "", false},
		{"truncated", js, `[{"question":"q","ans`, "", false},
		{"trailing text", js, good + " done", "", false},
		{"wrong key", js, `[{"question":"q","back":"a"}]`, "", false},
		{"no schema", &Expect{Format: JSON}, `{"a":1}`, `{"a":1}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.e.Output(c.in)
			if (err == nil) != c.ok || got != c.want {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestCheck(t *testing.T) {
	for _, c := range []struct {
		e  *Expect
		ok bool
	}{
		{nil, true},
		{&Expect{Format: JSON, Schema: cards}, true},
		{&Expect{Format: "xml"}, false},
		{&Expect{Format: Text, Schema: cards}, false},
		{&Expect{Format: JSON, Schema: json.RawMessage(`{"type":"nope"}`)}, false},
		{&Expect{Format: JSON, Schema: json.RawMessage(`{"$ref":"file:///etc/passwd"}`)}, false},
		{&Expect{Format: JSON, Schema: json.RawMessage(`{"$ref":"http://127.0.0.1/x"}`)}, false},
	} {
		if err := c.e.Check(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.e, err)
		}
	}
}
