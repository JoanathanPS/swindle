# Tasks

## Phase 1: single machine
- [x] Protocol, store with migrations, key and token hashing
- [x] Coordinator: worker join, WebSocket channel, heartbeats
- [x] Agent: join, run, status, reconnect with jittered backoff
- [x] Agent refuses an exposed or non-local Ollama
- [x] `/v1/models`, `/v1/chat/completions` (streaming too), `/v1/embeddings`
- [x] Official OpenAI Python client works against the coordinator (fake Ollama)
- [x] Same check with real Ollama on the PC

## Phase 2: multiple machines and failover
- [x] Scheduler: filters, scoring, RAM accounting
- [x] Leases, requeue, retries, cooldown for broken workers
- [x] Fake worker harness: slow, failing, disconnecting, silent, duplicate results
- [x] Test on PC + laptop, killing one mid-job
- [x] Scheduler counts the measured RAM of a loaded model when it plans to unload it

## Phase 3: async jobs
- [x] `/v1/jobs` create, read, list, cancel
- [x] Task policies, output validation, queue timeout, restart recovery
- [x] 50 mixed jobs all reach a final state; broken JSON is retried

## Phase 4: cloud overflow
- [x] Gemini and Groq adapters, daily caps, fallback rules (tested against a fake provider)
- [ ] Same check with real free-tier keys
- [x] Per-request local-only switch

## Phase 5: dashboard and metrics
- [x] `/admin` dashboard
- [x] `/metrics`

## Phase 6: benchmark and packaging
- [x] `bench/` with 50 jobs, three configurations, chaos test
- [x] CI: tests, vet, lint, cross-compile
- [x] Release builds (tag `v*` to publish) and install docs per OS
- [ ] First tagged release
- [ ] Optional: built-in "install as a service" command (today: documented per OS)
- [x] Real benchmark numbers on PC + laptop
