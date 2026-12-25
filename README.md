# workpool

[![CI](https://github.com/JoanathanPS/swindle/actions/workflows/ci.yml/badge.svg)](https://github.com/JoanathanPS/swindle/actions/workflows/ci.yml)

**Turn the old laptops and lab PCs around you into a private AI backend, no GPU and no open ports needed.**
workpool joins any mix of Windows, macOS and Linux machines into one OpenAI-compatible API. Each machine runs
[Ollama](https://ollama.com) and a small agent that dials out to a coordinator. The coordinator sends every job to a
machine with enough free RAM and a model that has passed a test for that kind of task, and moves the job elsewhere when a
laptop lid closes halfway through.

```mermaid
flowchart LR
  app[Your app<br/>any OpenAI client] -->|API key| co[workpool-server]
  a1[old laptop<br/>agent + Ollama] -->|outbound connection| co
  a2[lab PC<br/>agent + Ollama] -->|outbound connection| co
  co -.->|optional, off by default,<br/>daily cap| cloud[Gemini / Groq free tier]
```

- **Made for CPUs.** Jobs are placed by free RAM and by the speed each machine really reached.
- **Workers open no ports.** Ollama stays on `127.0.0.1` and the agent only connects out.
- **Async jobs are first-class.** Submit, close your app, collect the result later. Broken JSON is caught and retried.
- **Quality-aware.** Tasks only go to models that passed your tests for that task.
- **Private by default.** Prompts and answers are never logged. The cloud is off unless you add a key.

Status: works in automated tests on all three systems, and on a real pool of two Windows machines, also when one of them is
killed in the middle of the work. Details are in [STATUS.md](STATUS.md).

## Quick start

One machine, about five minutes plus the model download. You need [Go 1.27+](https://go.dev/dl/) and Ollama.

```sh
ollama pull llama3.2:3b
ollama pull embeddinggemma
go install github.com/JoanathanPS/swindle/cmd/workpool-server@latest
go install github.com/JoanathanPS/swindle/cmd/workpool-agent@latest
```

1. Start the coordinator. The first start prints an **admin key** for the dashboard at <http://127.0.0.1:8090/admin>.

   ```sh
   workpool-server serve
   ```

2. In a second terminal, create a key for your app and a join token for this machine.

   ```sh
   workpool-server key create my-app
   workpool-server token create
   ```

3. Join and start the worker.

   ```sh
   workpool-agent join --server http://127.0.0.1:8090 --token wpj_...
   workpool-agent run
   ```

4. Use it from any OpenAI client.

   ```python
   from openai import OpenAI
   client = OpenAI(base_url="http://127.0.0.1:8090/v1", api_key="wp_...")
   r = client.chat.completions.create(model="auto", messages=[{"role": "user", "content": "Why is the sky blue?"}])
   print(r.choices[0].message.content)
   ```

To add more machines, or start workpool automatically, see [docs/INSTALL.md](docs/INSTALL.md).

## API

| Endpoint | Purpose |
|---|---|
| `GET /v1/models` | Models the pool can serve now |
| `POST /v1/chat/completions` | Chat, streaming or not |
| `POST /v1/embeddings` | Embeddings |
| `POST /v1/jobs`, `GET /v1/jobs/{id}`, `GET /v1/jobs?status=`, `DELETE /v1/jobs/{id}` | Async jobs |
| `GET /admin`, `GET /metrics`, `GET /healthz` | Dashboard, Prometheus metrics, health |

Use `"model": "auto"` to let the pool choose. The header `X-Workpool-Task` (`chat`, `summary`, `flashcards`, `quiz`,
`citation`, `code`, `embed`, `other`) picks the policy, and `X-Workpool-Local-Only: true` keeps a request off the cloud.
Replies name the machine and model in `X-Workpool-Served-By` and `X-Workpool-Model`.

An async job wraps a normal request and can demand a format:

```json
{
  "task": "flashcards",
  "request": {"model": "auto", "messages": [{"role": "user", "content": "Make 5 flashcards about cells ..."}]},
  "expect": {"format": "json", "schema": {"type": "array", "minItems": 5}}
}
```

Optional fields: `type` (`chat` or `embeddings`), `queue_timeout_s`, `local_only`.

Policies live in one YAML file. Print the built-in one with `workpool-server policy`, edit it, and pass it with `--policy`.

## How it compares

Checked in December 2026 against each project's own documentation. If you have GPUs, these are the better choice.

| | workpool | [GPUStack](https://docs.gpustack.ai) | [exo](https://github.com/exo-explore/exo) | [Olla](https://thushan.github.io/olla/) |
|---|---|---|---|---|
| Best at | Many small jobs on spare CPUs | Serving models on GPU servers | One big model split over several devices | Load balancing endpoints you already run |
| Worker systems | Windows, macOS, Linux | Linux | macOS, Linux | Any endpoint it can reach |
| Workers accept incoming connections | No | Yes | Yes, on the local network | Yes, the endpoints |
| Splits one model over machines | No | Yes | Yes | No |
| Async job queue with output checks | Yes | Not documented | Not documented | Not documented |
| Picks models by your test results | Yes | Not documented | Not documented | Not documented |

What workpool does **not** do: it does not make a single answer faster, because each job runs on one machine. It cannot
run a model that fits on none of your machines. Small CPU models are slow (7 to 9 tokens per second on our test PC) and
make mistakes.

## More

[Install and add machines](docs/INSTALL.md) · [Security](docs/SECURITY.md) · [Architecture](docs/ARCHITECTURE.md) ·
[Decisions](docs/DECISIONS.md) · [Benchmarks](docs/BENCHMARKS.md) · [Status](STATUS.md)
