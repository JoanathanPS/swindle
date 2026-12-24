package agent

import (
	"context"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/process"
)

// System reads the state of this machine. Tests replace it.
type System interface {
	Cores() int
	RAM() (total, free int64, err error)
	// OllamaRAM returns the memory Ollama's processes hold, or 0 if unknown.
	OllamaRAM(ctx context.Context) int64
}

type realSystem struct {
	procs   []*process.Process
	scanned time.Time
}

func (*realSystem) Cores() int {
	if n, err := cpu.Counts(false); err == nil && n > 0 {
		return n
	}
	n, _ := cpu.Counts(true)
	return n
}

func (*realSystem) RAM() (int64, int64, error) {
	v, err := mem.VirtualMemory()
	if err != nil {
		return 0, 0, err
	}
	return int64(v.Total), int64(v.Available), nil //nolint:gosec // RAM sizes fit
}

// OllamaRAM is called from one goroutine at a time.
func (s *realSystem) OllamaRAM(ctx context.Context) int64 {
	// Listing every process is slow on Windows, so do it only every few seconds.
	if time.Since(s.scanned) > 5*time.Second {
		all, err := process.ProcessesWithContext(ctx)
		if err != nil {
			return 0
		}
		s.procs = s.procs[:0]
		for _, p := range all {
			name, err := p.NameWithContext(ctx)
			name = strings.ToLower(name)
			if err == nil && (strings.HasPrefix(name, "ollama") || strings.HasPrefix(name, "llama-server")) {
				s.procs = append(s.procs, p)
			}
		}
		s.scanned = time.Now()
	}
	var sum int64
	for _, p := range s.procs {
		if m, err := p.MemoryInfoWithContext(ctx); err == nil {
			sum += int64(m.RSS) //nolint:gosec // RAM sizes fit
		}
	}
	return sum
}

// RAM returns this machine's total and free memory in bytes.
func RAM() (total, free int64, err error) { return (&realSystem{}).RAM() }
