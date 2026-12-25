// Package scheduler picks a worker for a job. It does no I/O and reads no clock,
// so every rule can be tested directly.
package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/JoanathanPS/swindle/internal/policy"
	"github.com/JoanathanPS/swindle/internal/protocol"
)

// Speed is how fast a model runs, in tokens per second.
type Speed struct{ Output, Prompt float64 }

// Worker is a snapshot of one machine.
type Worker struct {
	ID, Name      string
	LastHeartbeat time.Time
	OllamaUp      bool
	Models        []protocol.Model
	FreeRAM       int64
	Running, Max  int
	AllowPull     bool
	// Reserved is RAM promised to jobs whose model may not be loaded yet.
	Reserved      int64
	CooldownUntil time.Time
	Speeds        map[string]Speed // measured on this worker, by canonical model name
}

// Job is what the scheduler needs to know about a job.
type Job struct {
	Kind         string
	Task         policy.Task
	Model        string // canonical name, or "" for any allowed model
	PromptTokens int
	OutputTokens int
	FailedOn     map[string]bool // workers that already failed this job
}

// Params are the coordinator's settings and measurements.
type Params struct {
	Margin       int64 // RAM to keep free on top of the model
	LoadedFloor  int64 // RAM that must be free when the model is already loaded
	HeartbeatMax time.Duration
	AllowPull    bool
	Peaks        map[string]int64            // highest RAM use observed, by canonical name
	Seeds        map[string]policy.Footprint // starting values, by canonical name
}

// Choice is an assignment.
type Choice struct {
	WorkerID  string
	Model     string // as installed on the worker
	Expected  time.Duration
	Score     float64
	Footprint int64
	Unload    []string
	Pull      bool
}

// Decision is the outcome of Pick.
type Decision struct {
	Best *Choice
	// Waiting is true when some worker could take the job once it is free.
	Waiting bool
	// Reasons says, per worker, why it cannot take the job.
	Reasons []string
}

const (
	mb = 1 << 20
	gb = 1 << 30
	// Rough disk speed for loading a model: 430-490 MB/s were measured on an NVMe drive.
	loadBytesPerSec = 400 * mb
	pullSeconds     = 900
)

// Footprint returns the RAM a model needs.
func (p Params) Footprint(model string, size int64) int64 {
	name := policy.Canonical(model)
	seed := p.Seeds[name].RAMMB * mb
	if peak := p.Peaks[name]; peak > 0 {
		return max(seed, peak)
	}
	if seed > 0 {
		return seed
	}
	// Unknown model: weights plus room for the context and the runtime.
	return size + size/4 + 500*mb
}

func (p Params) speed(w Worker, model string, size int64) Speed {
	name := policy.Canonical(model)
	seed := p.Seeds[name]
	s := w.Speeds[name]
	// Speed falls roughly in proportion to model size. The reference is llama3.2:3b on 6 cores.
	scale := 1.0
	if size > 0 {
		scale = 2.0 * gb / float64(size)
	}
	pick := func(measured, seeded, fallback float64) float64 {
		if measured > 0 {
			return measured
		}
		if seeded > 0 {
			return seeded
		}
		return max(fallback, 0.5)
	}
	return Speed{Output: pick(s.Output, seed.OutputTPS, 8*scale), Prompt: pick(s.Prompt, seed.PromptTPS, 90*scale)}
}

func (p Params) expected(w Worker, m protocol.Model, j Job, pull bool) time.Duration {
	s := p.speed(w, m.Name, m.SizeBytes)
	sec := 0.5 + float64(j.PromptTokens)/s.Prompt
	if j.Kind != protocol.KindEmbed {
		sec += float64(j.OutputTokens) / s.Output
	}
	if m.LoadedBytes == 0 {
		sec += 1 + float64(m.SizeBytes)/loadBytesPerSec
	}
	if pull {
		sec += pullSeconds
	}
	return time.Duration(sec * float64(time.Second))
}

// held estimates the RAM that unloading a model gives back. Ollama reports only weights
// and context, which for a small model can be half of what its process holds.
func (p Params) held(m protocol.Model) int64 {
	return max(m.LoadedBytes, p.Peaks[policy.Canonical(m.Name)])
}

func human(b int64) string { return fmt.Sprintf("%.1f GB", float64(b)/gb) }

// fit checks RAM. It returns the models to unload first, or a reason why it cannot work.
func (p Params) fit(w Worker, m protocol.Model) (unload []string, footprint int64, reason string) {
	footprint = p.Footprint(m.Name, m.SizeBytes)
	free := w.FreeRAM - w.Reserved
	if m.LoadedBytes > 0 {
		if free < p.LoadedFloor {
			return nil, 0, fmt.Sprintf("%s is loaded but only %s RAM is free", m.Name, human(max(free, 0)))
		}
		return nil, 0, ""
	}
	need := footprint + p.Margin
	if free >= need {
		return nil, footprint, ""
	}
	if w.Running == 0 { // never unload a model that is in use
		others := []protocol.Model{}
		for _, o := range w.Models {
			if o.LoadedBytes > 0 && o.Name != m.Name {
				others = append(others, o)
			}
		}
		sort.Slice(others, func(i, j int) bool { return p.held(others[i]) > p.held(others[j]) })
		for _, o := range others {
			free += p.held(o)
			unload = append(unload, o.Name)
			if free >= need {
				return unload, footprint, ""
			}
		}
	}
	return nil, 0, fmt.Sprintf("%s needs %s free RAM (%s + %s margin), %s available",
		m.Name, human(need), human(footprint), human(p.Margin), human(max(free, 0)))
}

// models lists what w could run for j.
func (p Params) models(w Worker, j Job) (out []protocol.Model, pull map[string]bool) {
	installed := map[string]bool{}
	for _, m := range w.Models {
		name := policy.Canonical(m.Name)
		installed[name] = true
		if (j.Model == "" || j.Model == name) && m.Can(j.Kind) {
			if _, ok := j.Task.PassRate(name); ok {
				out = append(out, m)
			}
		}
	}
	pull = map[string]bool{}
	if p.AllowPull && w.AllowPull && len(out) == 0 {
		names := j.Task.Names()
		if j.Model != "" {
			names = []string{j.Model}
		}
		for _, n := range names {
			if _, ok := j.Task.PassRate(n); ok && !installed[n] {
				pull[n] = true
				out = append(out, protocol.Model{Name: n})
			}
		}
	}
	return out, pull
}

// Pick returns the best assignment, or the reasons why there is none.
func Pick(j Job, workers []Worker, now time.Time, p Params) Decision {
	var d Decision
	var fresh, tried []Choice
	freshBusy := false
	no := func(w Worker, format string, a ...any) {
		d.Reasons = append(d.Reasons, w.Name+": "+fmt.Sprintf(format, a...))
	}
	for _, w := range workers {
		if age := now.Sub(w.LastHeartbeat); age >= p.HeartbeatMax {
			no(w, "no heartbeat for %ds", int(age.Seconds()))
			continue
		}
		if !w.OllamaUp {
			no(w, "Ollama is not available")
			continue
		}
		models, pull := p.models(w, j)
		if len(models) == 0 {
			if j.Model != "" {
				no(w, "%s is not installed", j.Model)
			} else {
				no(w, "no installed model is allowed for this task")
			}
			continue
		}
		if w.Running >= w.Max {
			// RAM cannot be judged while another job runs, so assume it will fit later.
			d.Waiting = true
			freshBusy = freshBusy || !j.FailedOn[w.ID]
			no(w, "busy")
			continue
		}
		for _, m := range models {
			unload, footprint, reason := p.fit(w, m)
			if reason != "" {
				no(w, "%s", reason)
				continue
			}
			if now.Before(w.CooldownUntil) {
				d.Waiting = true
				no(w, "paused after repeated errors")
				break
			}
			rate, _ := j.Task.PassRate(m.Name)
			exp := p.expected(w, m, j, pull[m.Name])
			c := Choice{WorkerID: w.ID, Model: m.Name, Expected: exp, Score: rate / exp.Seconds(),
				Footprint: footprint, Unload: unload, Pull: pull[m.Name]}
			if j.FailedOn[w.ID] {
				tried = append(tried, c)
			} else {
				fresh = append(fresh, c)
			}
		}
	}
	switch {
	case len(fresh) > 0:
		d.Best = best(fresh)
	case freshBusy:
		// A worker that has not failed this job is only busy, so wait for it.
	case len(tried) > 0:
		d.Best = best(tried)
	}
	if len(workers) == 0 {
		d.Reasons = []string{"no worker is connected"}
	}
	return d
}

func best(cs []Choice) *Choice {
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.WorkerID != b.WorkerID {
			return a.WorkerID < b.WorkerID
		}
		return a.Model < b.Model
	})
	return &cs[0]
}
