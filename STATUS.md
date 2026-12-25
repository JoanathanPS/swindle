# Status

Last updated: 2026-12-25

All six phases are built. It runs on a real pool of two Windows machines. What is left needs other systems or real keys, see below.

## Tested

| What | How |
|---|---|
| Killed, frozen and silent workers, lease expiry, late and forged results, restart, cancel | Go tests with scripted workers over real WebSockets |
| 50 mixed jobs with broken JSON and a dying worker | Go test, and `bench/run.py` against the built programs with fake models |
| Chat, streaming and embeddings through the official OpenAI Python client | Real Ollama on the PC (llama3.2:3b, embeddinggemma) |
| Cloud overflow, quota, 429 fallback | Go tests against a fake provider |
| Dashboard: login, job details, new key, join token, revoke, dark mode, phone width | Headless Chrome |
| Real benchmark on one PC, and on a laptop and a PC together | See [docs/BENCHMARKS.md](docs/BENCHMARKS.md) |
| `gemma3:4b` through workpool | 16 GB laptop, flashcards and quizzes |
| Agent killed in the middle of 50 real jobs, started again after 2 minutes | Laptop and PC, coordinator reached through an SSH tunnel |
| Coordinator stopped and started | Both real agents reconnected by themselves |

CI runs the Go tests with the race detector on Linux, Windows and macOS, and builds all five targets.

## Not tested yet

- More than two real machines at once, and pulling a real network cable
- The agent on real macOS and Linux machines with Ollama
- Gemini and Groq with real keys
- The autostart instructions in docs/INSTALL.md

## Next

1. Add free-tier keys and run `--config cloud-only`.
2. Tag `v0.1.0` to publish binaries.
3. Choose a licence. Without one, others may read the code but not reuse it.
