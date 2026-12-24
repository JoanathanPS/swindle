// Package protocol defines the messages exchanged between coordinator and agent.
// Every WebSocket frame is one JSON-encoded Message.
package protocol

import (
	"encoding/json"
	"slices"
	"strings"
)

// Version is bumped when a change would break older agents.
const Version = 1

// Message types. The comment shows who sends each one.
const (
	TypeHeartbeat = "heartbeat" // agent
	TypeProgress  = "progress"  // agent: zero or more output chunks; also renews the lease
	TypeResult    = "result"    // agent: the attempt is over
	TypeAssign    = "assign"    // coordinator
	TypeCancel    = "cancel"    // coordinator
)

// Kinds of work.
const (
	KindChat  = "chat"
	KindEmbed = "embed"
)

// Message is the envelope. Exactly one payload field matches Type.
type Message struct {
	Type      string     `json:"type"`
	Heartbeat *Heartbeat `json:"heartbeat,omitempty"`
	Progress  *Progress  `json:"progress,omitempty"`
	Result    *Result    `json:"result,omitempty"`
	Assign    *Assign    `json:"assign,omitempty"`
	Cancel    *Cancel    `json:"cancel,omitempty"`
}

// Model is one model installed on a worker.
type Model struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	// LoadedBytes is the memory the model holds now, or 0 when it is not loaded.
	LoadedBytes int64 `json:"loaded_bytes,omitempty"`
	// Capabilities as Ollama reports them, such as "completion" or "embedding".
	Capabilities []string `json:"capabilities,omitempty"`
}

// Can reports whether the model supports a kind of work.
func (m Model) Can(kind string) bool {
	want := "completion"
	if kind == KindEmbed {
		want = "embedding"
	}
	if len(m.Capabilities) > 0 {
		return slices.Contains(m.Capabilities, want)
	}
	// Old Ollama versions do not report capabilities, so go by the name.
	return strings.Contains(m.Name, "embed") == (kind == KindEmbed)
}

// Heartbeat describes the worker right now.
type Heartbeat struct {
	Protocol       int     `json:"protocol"`
	AgentVersion   string  `json:"agent_version"`
	OS             string  `json:"os"`
	Arch           string  `json:"arch"`
	CPUCores       int     `json:"cpu_cores"`
	TotalRAM       int64   `json:"total_ram"`
	FreeRAM        int64   `json:"free_ram"`
	OllamaUp       bool    `json:"ollama_up"`
	OllamaError    string  `json:"ollama_error,omitempty"`
	Models         []Model `json:"models"`
	Running        int     `json:"running"`
	MaxConcurrency int     `json:"max_concurrency"`
	AllowPull      bool    `json:"allow_pull,omitempty"`
}

// Assign asks the agent to run one attempt.
type Assign struct {
	AttemptID string          `json:"attempt_id"`
	JobID     string          `json:"job_id"`
	Kind      string          `json:"kind"`
	Model     string          `json:"model"`
	Request   json.RawMessage `json:"request"` // OpenAI request body, model already filled in
	// Unload lists idle models to drop first so that Model fits in RAM.
	Unload []string `json:"unload,omitempty"`
	// Pull is set when the model is missing and must be downloaded first.
	Pull bool `json:"pull,omitempty"`
	// TimeoutMS bounds the whole attempt.
	TimeoutMS int64 `json:"timeout_ms"`
}

// Cancel stops an attempt. Unknown attempts are ignored.
type Cancel struct {
	AttemptID string `json:"attempt_id"`
}

// Progress carries raw OpenAI stream chunks. An empty list means "alive, still
// loading the model or reading the prompt".
type Progress struct {
	AttemptID string            `json:"attempt_id"`
	Chunks    []json.RawMessage `json:"chunks,omitempty"`
}

// Error codes an agent can report.
const (
	ErrOllama    = "ollama_error"
	ErrStalled   = "stalled"
	ErrTimeout   = "timeout"
	ErrBusy      = "busy"
	ErrCancelled = "cancelled"
	ErrRequest   = "bad_request" // Ollama rejected the request itself; retrying cannot help
	ErrPull      = "pull_failed"
	ErrLowMemory = "low_memory"
)

// Result ends an attempt.
type Result struct {
	AttemptID string `json:"attempt_id"`
	OK        bool   `json:"ok"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
	// Output is the full response body for embeddings. Chat output travels in Progress.
	Output json.RawMessage `json:"output,omitempty"`
	Timing Timing          `json:"timing"`
}

// Timing is measured on the worker.
type Timing struct {
	TotalMS      int64 `json:"total_ms"`
	TTFTMS       int64 `json:"ttft_ms,omitempty"`
	PromptTokens int   `json:"prompt_tokens,omitempty"`
	OutputTokens int   `json:"output_tokens,omitempty"`
	// WasLoaded tells whether the model was in memory before the attempt, so
	// load time is not mistaken for slow prompt reading.
	WasLoaded bool `json:"was_loaded,omitempty"`
	// PeakRAM is the most memory Ollama used, 0 if it could not be attributed to this model.
	PeakRAM int64 `json:"peak_ram,omitempty"`
}

// JoinRequest trades a single-use join token for a worker credential.
type JoinRequest struct {
	Token        string `json:"token"`
	Name         string `json:"name"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agent_version"`
}

// JoinResponse is returned once. The coordinator keeps only a hash of Credential.
type JoinResponse struct {
	WorkerID   string `json:"worker_id"`
	Credential string `json:"credential"`
}
