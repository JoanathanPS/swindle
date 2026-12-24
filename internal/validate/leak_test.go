package validate

import (
	"encoding/json"
	"strings"
	"testing"
)

// Validation errors are logged, and model output must never reach the logs.
func TestErrorsDoNotQuoteOutput(t *testing.T) {
	for _, c := range [][2]string{
		{`{"enum":["a"]}`, `"SECRET"`},
		{`{"const":1}`, `"SECRET"`},
		{`{"type":"string","pattern":"^x"}`, `"SECRET"`},
		{`{"type":"string","format":"email"}`, `"SECRET"`},
		{`{"type":"object","additionalProperties":false}`, `{"SECRET":1}`},
		{`{"type":"object","additionalProperties":{"type":"integer"}}`, `{"SECRET":"x"}`},
		{`{"type":"object","propertyNames":{"maxLength":2}}`, `{"SECRET":1}`},
		{`{}`, `SECRET`},
		{`{}`, `{"a":SECRET}`},
	} {
		_, err := (&Expect{Format: "json", Schema: json.RawMessage(c[0])}).Output(c[1])
		if err == nil {
			if !strings.Contains(c[0], "format") { // formats are not enforced
				t.Errorf("%s accepted %s", c[0], c[1])
			}
			continue
		}
		t.Log(err)
		if s := err.Error(); strings.Contains(s, "SECRET") || strings.Contains(s, "'S'") {
			t.Errorf("%s: %s", c[0], s)
		}
	}
}
