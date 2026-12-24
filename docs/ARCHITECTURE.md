# Architecture

workpool pools ordinary machines into one private, OpenAI-compatible AI backend. There are two programs.

```mermaid
flowchart LR
  app[Your app<br/>OpenAI client] -->|HTTP + API key| co
  subgraph host[One machine you control]
    co[workpool-server<br/>coordinator]
    db[(SQLite)]
    co --- db
  end
  a1[workpool-agent<br/>old laptop] -->|outbound WebSocket| co
  a2[workpool-agent<br/>lab PC] -->|outbound WebSocket| co
  a1 -->|127.0.0.1 only| o1[Ollama]
  a2 -->|127.0.0.1 only| o2[Ollama]
  co -.->|optional overflow,<br/>daily cap| cloud[Gemini / Groq<br/>free tiers]
```

- **`workpool-server`** is the only part anything connects to. It holds the API, the queue, the scheduler, the
  dashboard and the database.
- **`workpool-agent`** runs next to Ollama. It dials *out* to the coordinator and never listens on a port, so a
  worker needs no port forwarding, firewall rule or VPN.

Whoever runs the coordinator must make it reachable to the workers. Workers on other networks need a public or
tailnet address for the *coordinator*, with HTTPS. See [SECURITY.md](SECURITY.md).

## Packages

| Package | Job |
|---|---|
| `internal/protocol` | Messages exchanged over the WebSocket |
| `internal/store` | SQLite schema, migrations, queries |
| `internal/policy` | Task policy file: which model may do which task |
| `internal/scheduler` | Pure functions: filter workers, estimate duration, score. No I/O, so fully unit-tested |
| `internal/validate` | JSON and JSON Schema checks on model output |
| `internal/openai` | Request parsing and assembling streamed chunks into one response |
| `internal/cloud` | Gemini and Groq adapters |
| `internal/coordinator` | Worker hub, dispatcher (queue, leases, retries), HTTP API, dashboard, metrics |
| `internal/agent` | Heartbeats, job execution, reconnects |
| `internal/ollama` | Client for the local Ollama |
| `internal/fake` | Fake Ollama and scripted fake workers, for tests and demos |

## Life of a job

```mermaid
stateDiagram-v2
  [*] --> queued
  queued --> running: worker or cloud picked
  running --> succeeded: valid output
  running --> queued: worker lost, lease expired, error or invalid output
  running --> failed: attempts used up
  queued --> failed: no route can ever serve it
  queued --> cancelled
  running --> cancelled
  succeeded --> [*]
  failed --> [*]
  cancelled --> [*]
```

Live chat, live embeddings and async jobs all go through the same dispatcher. A live request differs in three ways:
it is served before async jobs, it does not wait long for a worker, and its content is never written to the database.

1. **Pick.** The scheduler drops workers that fail a hard filter and scores the rest.
2. **Lease.** The attempt gets a lease of 3x its expected duration, at least 60 s. Every progress message renews it.
3. **Run.** The agent always streams from Ollama, even for non-streaming requests, so progress is real progress and
   not just "the process still exists". The coordinator assembles the chunks when the caller wants one response.
4. **Finish.** Output is validated if the job declared a format. The first result for a job wins and later ones are dropped.

## Scheduling

Hard filters, all required:

| Filter | Rule |
|---|---|
| Alive | Connected, heartbeat under 15 s old, Ollama up |
| Model | Installed, or pulling is allowed on both sides |
| Policy | The task's policy allows the model at or above its minimum pass rate |
| Slot | Fewer running jobs than the worker's limit (default 1) |
| RAM | Free RAM >= model footprint + 1 GB margin. If the model is already loaded, only a 300 MB floor applies |
| Health | Not in a cooldown after repeated errors |

RAM held by *other* idle models counts as available, and the agent is told to unload them first.

`score = pass rate / expected seconds`, where expected seconds = load time (if not loaded) + prompt tokens / prompt speed
+ output tokens / output speed. Speeds start from the measurements in [BENCHMARKS.md](BENCHMARKS.md) and are replaced by
what each worker actually achieves. An already loaded model wins naturally because its load time is zero.

A job avoids a worker that already failed it, if another suitable worker exists, even when that one is busy.

## Data

SQLite in WAL mode: `workers`, `worker_models`, `model_footprints`, `jobs`, `job_attempts`, `api_keys`,
`worker_tokens`, `task_policies`, `cloud_usage`, `settings`. Migrations run on start and are tracked with
`PRAGMA user_version`.

The queue lives in memory and is mirrored to `jobs`. After a restart, unfinished async jobs are loaded and queued again.
