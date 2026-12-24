// Package coordinator holds the queue, the worker connections and the HTTP API.
package coordinator

import (
	"time"
)

// Version is set at build time.
var Version = "dev"

// Config holds the tunable limits. Start from DefaultConfig.
type Config struct {
	RAMMargin        int64 // bytes to keep free on top of a model
	LoadedFloor      int64 // bytes that must be free when the model is already loaded
	HeartbeatMax     time.Duration
	DropAfter        time.Duration // silence after which a connection counts as dead
	MinLease         time.Duration
	LeaseFactor      float64
	JobTimeout       time.Duration // for one attempt
	MaxLocalAttempts int
	LiveWait         time.Duration // how long a live request may wait for a busy worker
	QueueTimeout     time.Duration // after this an async job may go to the cloud
	MaxQueueTime     time.Duration // after this a queued async job fails
	Cooldown         time.Duration // first pause of a worker after an error; doubles each time
	MaxCooldown      time.Duration
	MaxQueued        int
	AllowPull        bool
	Retention        time.Duration // how long results of async jobs are kept
	Tick             time.Duration
	LogContent       bool // debug only: log prompts and outputs
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		RAMMargin: 1 << 30, LoadedFloor: 300 << 20,
		HeartbeatMax: 15 * time.Second, DropAfter: 30 * time.Second,
		MinLease: time.Minute, LeaseFactor: 3, JobTimeout: 15 * time.Minute, MaxLocalAttempts: 2,
		LiveWait: 20 * time.Second, QueueTimeout: 10 * time.Minute, MaxQueueTime: 24 * time.Hour,
		Cooldown: 5 * time.Second, MaxCooldown: 5 * time.Minute, MaxQueued: 10_000,
		Retention: 7 * 24 * time.Hour, Tick: time.Second,
	}
}
