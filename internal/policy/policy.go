// Package policy decides which models may do which task.
package policy

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

//go:embed default.yaml
var defaultYAML []byte

// Default returns the text of the built-in policy file.
func Default() []byte { return defaultYAML }

// Other is the task used when a request names none.
const Other = "other"

// Embed is the default task of embedding requests.
const Embed = "embed"

// Task holds the rules for one kind of work.
type Task struct {
	// CloudOnly means no local model passed this task.
	CloudOnly bool `yaml:"cloud_only" json:"cloud_only"`
	// NoCloud keeps the task on local machines whatever else is configured.
	NoCloud     bool    `yaml:"no_cloud" json:"no_cloud"`
	MinPassRate float64 `yaml:"min_pass_rate" json:"min_pass_rate"`
	// Models maps a model name, or "*" for any other model, to its measured pass rate.
	Models map[string]float64 `yaml:"models" json:"models"`
	// OutputTokens is a typical answer length, used to estimate duration.
	OutputTokens int `yaml:"output_tokens" json:"output_tokens"`
}

// Footprint seeds what the scheduler knows about a model before it has run here.
type Footprint struct {
	RAMMB     int64   `yaml:"ram_mb"`
	OutputTPS float64 `yaml:"output_tps"`
	PromptTPS float64 `yaml:"prompt_tps"`
}

// File is the whole policy file.
type File struct {
	Tasks  map[string]Task      `yaml:"tasks"`
	Models map[string]Footprint `yaml:"models"`
}

// Parse reads YAML. JSON works too, because YAML includes it.
func Parse(b []byte) (*File, error) {
	var f File
	d := yaml.NewDecoder(strings.NewReader(string(b)))
	d.KnownFields(true)
	if err := d.Decode(&f); err != nil {
		return nil, fmt.Errorf("policy file: %w", err)
	}
	if _, ok := f.Tasks[Other]; !ok {
		return nil, errors.New(`policy file: task "other" is required, because it is the default`)
	}
	for name, t := range f.Tasks {
		if t.CloudOnly && t.NoCloud {
			return nil, fmt.Errorf("policy file: task %q is both cloud_only and no_cloud", name)
		}
		if !t.CloudOnly && len(t.Models) == 0 {
			return nil, fmt.Errorf("policy file: task %q allows no model", name)
		}
		for m, r := range t.Models {
			if r < 0 || r > 1 {
				return nil, fmt.Errorf("policy file: task %q, model %q: pass rate must be between 0 and 1", name, m)
			}
		}
	}
	return &f, nil
}

// Load reads path, or the built-in policy when path is empty.
func Load(path string) (*File, error) {
	if path == "" {
		return Parse(defaultYAML)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Canonical gives Ollama names their implicit tag: "gemma3" means "gemma3:latest".
func Canonical(model string) string {
	if model == "" || strings.Contains(model[strings.LastIndex(model, "/")+1:], ":") {
		return model
	}
	return model + ":latest"
}

// PassRate returns the pass rate of a model for a task and whether it is allowed.
func (t Task) PassRate(model string) (float64, bool) {
	if t.CloudOnly {
		return 0, false
	}
	model = Canonical(model)
	rate, ok := t.Models["*"]
	for m, r := range t.Models {
		if m != "*" && Canonical(m) == model {
			rate, ok = r, true
		}
	}
	return rate, ok && rate >= t.MinPassRate
}

// Names lists the models a task allows by name, best first.
func (t Task) Names() []string {
	var out []string
	for m := range t.Models {
		if _, ok := t.PassRate(m); ok && m != "*" {
			out = append(out, Canonical(m))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := t.PassRate(out[i])
		b, _ := t.PassRate(out[j])
		if a != b {
			return a > b
		}
		return out[i] < out[j]
	})
	return out
}

// TaskNames lists the configured tasks.
func (f *File) TaskNames() []string {
	out := make([]string, 0, len(f.Tasks))
	for n := range f.Tasks {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
