# Tasks

## Phase 1: single machine
- [ ] Protocol, store with migrations, key and token hashing
- [ ] Coordinator: worker join, WebSocket channel, heartbeats
- [ ] Agent: join, run, status, reconnect with jittered backoff
- [ ] Agent refuses an exposed or non-local Ollama
- [ ] `/v1/models`, `/v1/chat/completions` (streaming too), `/v1/embeddings`
- [ ] Official OpenAI Python client works against the coordinator (fake Ollama)
- [ ] Same check with real Ollama on the PC

## Phase 2: multiple machines and failover
- [ ] Scheduler: filters, scoring, RAM accounting
- [ ] Leases, requeue, retries, cooldown for broken workers
- [ ] Fake worker harness: slow, failing, disconnecting, silent, duplicate results
- [ ] Test on PC + laptop, killing one mid-job

## Phase 3: async jobs
- [ ] `/v1/jobs` create, read, list, cancel
- [ ] Task policies, output validation, queue timeout, restart recovery
- [ ] 50 mixed jobs all reach a final state; broken JSON is retried

## Phase 4: cloud overflow
- [ ] Gemini and Groq adapters, daily caps, fallback rules
- [ ] Per-request local-only switch

## Phase 5: dashboard and metrics
- [ ] `/admin` dashboard
- [ ] `/metrics`

## Phase 6: benchmark and packaging
- [ ] `bench/` with 50 jobs, three configurations, chaos test
- [ ] CI: tests, vet, lint, cross-compile
- [ ] Release builds and install docs per OS
- [ ] Real benchmark numbers on PC + laptop
