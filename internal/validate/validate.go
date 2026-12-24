// Package validate checks model output against the format a job asked for.
package validate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Formats a job may declare.
const (
	Text = "text"
	JSON = "json"
)

// Expect is the output contract of a job.
type Expect struct {
	Format string          `json:"format"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

// noRemote stops a schema from making the coordinator read files or URLs through $ref.
type noRemote struct{}

func (noRemote) Load(url string) (any, error) {
	return nil, fmt.Errorf("remote $ref is not allowed: %s", url)
}

func compile(raw json.RawMessage) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noRemote{})
	const name = "mem:///schema.json"
	if err := c.AddResource(name, doc); err != nil {
		return nil, err
	}
	return c.Compile(name)
}

// Check reports whether the contract itself is usable. Call it when a job is submitted.
func (e *Expect) Check() error {
	if e == nil {
		return nil
	}
	switch e.Format {
	case "", Text:
		if len(e.Schema) > 0 {
			return errors.New(`expect.schema needs expect.format to be "json"`)
		}
		return nil
	case JSON:
		if len(e.Schema) == 0 {
			return nil
		}
		if _, err := compile(e.Schema); err != nil {
			return fmt.Errorf("expect.schema: %w", err)
		}
		return nil
	default:
		return fmt.Errorf(`expect.format must be "text" or "json", got %q`, e.Format)
	}
}

var fence = regexp.MustCompile("(?s)^```[A-Za-z]*[ \t]*\r?\n(.*?)\r?\n?```$")

// Output validates text and returns the cleaned version to store. A single code
// fence around the whole answer is removed, because small models often add one
// around otherwise correct JSON.
func (e *Expect) Output(text string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("the model returned no text")
	}
	if e == nil || e.Format != JSON {
		return text, nil
	}
	body := strings.TrimSpace(text)
	if m := fence.FindStringSubmatch(body); m != nil {
		body = strings.TrimSpace(m[1])
	}
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(body))
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return "", errors.New("output is not valid JSON: it ends too early")
		}
		return "", errors.New("output is not valid JSON")
	}
	if len(e.Schema) > 0 {
		s, err := compile(e.Schema)
		if err != nil {
			return "", err
		}
		if err := s.Validate(v); err != nil {
			return "", fmt.Errorf("output does not match the schema: %s", brokenRules(err))
		}
	}
	return body, nil
}

// brokenRules names the schema rules that failed. The library's own message quotes
// values and property names of the output, and these errors end up in logs.
func brokenRules(err error) string {
	var top *jsonschema.ValidationError
	if !errors.As(err, &top) {
		return "unknown rule"
	}
	var rules []string
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		for _, c := range e.Causes {
			walk(c)
		}
		if len(e.Causes) > 0 {
			return
		}
		_, at, _ := strings.Cut(e.SchemaURL, "#")
		rule := at + "/" + strings.Join(e.ErrorKind.KeywordPath(), "/")
		if len(rules) < 3 && !slices.Contains(rules, rule) {
			rules = append(rules, rule)
		}
	}
	walk(top)
	return strings.Join(rules, ", ")
}
