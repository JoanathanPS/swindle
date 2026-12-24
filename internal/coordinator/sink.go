package coordinator

import (
	"context"
	"encoding/json"
	"sync"
)

// outcome is how a job ended.
type outcome struct {
	OK       bool
	Response json.RawMessage // full response, when OK
	Code     string
	Message  string
	Model    string
	ServedBy string
}

// sink hands stream chunks from the dispatcher to one waiting HTTP request. It never
// blocks the dispatcher, so a slow client cannot hold up a worker's heartbeats.
type sink struct {
	mu     sync.Mutex
	chunks []json.RawMessage
	end    *outcome
	model  string
	by     string
	wake   chan struct{}
}

func newSink() *sink { return &sink{wake: make(chan struct{}, 1)} }

func (s *sink) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sink) push(model, by string, chunks ...json.RawMessage) {
	s.mu.Lock()
	s.model, s.by = model, by
	s.chunks = append(s.chunks, chunks...)
	s.mu.Unlock()
	s.signal()
}

func (s *sink) finish(o outcome) {
	s.mu.Lock()
	s.end = &o
	s.mu.Unlock()
	s.signal()
}

// next waits for more. The outcome is only returned once every chunk was handed out.
func (s *sink) next(ctx context.Context) (chunks []json.RawMessage, model, by string, end *outcome, err error) {
	for {
		s.mu.Lock()
		if len(s.chunks) > 0 {
			chunks, s.chunks = s.chunks, nil
			model, by = s.model, s.by
			s.mu.Unlock()
			return chunks, model, by, nil, nil
		}
		end = s.end
		s.mu.Unlock()
		if end != nil {
			return nil, "", "", end, nil
		}
		select {
		case <-ctx.Done():
			return nil, "", "", nil, ctx.Err()
		case <-s.wake:
		}
	}
}
