# Status

Last updated: 2026-12-25

All six phases are built. What is left needs real hardware or real keys, see below.

## Tested

| What | How |
|---|---|
| Killed, frozen and silent workers, lease expiry, late and forged results, restart, cancel | Go tests with scripted workers over real WebSockets |
| 50 mixed jobs with broken JSON and a dying worker | Go test, and `bench/run.py` against the built programs with fake models |
| Chat, streaming and embeddings through the official OpenAI Python client | Real Ollama on the PC (llama3.2:3b, embeddinggemma) |
| Cloud overflow, quota, 429 fallback | Go tests against a fake provider |
| Dashboard: login, job details, new key, join token, revoke, dark mode, phone width | Headless Chrome |
| Real benchmark on one PC | See [docs/BENCHMARKS.md](docs/BENCHMARKS.md) |

CI runs the Go tests with the race detector on Linux, Windows and macOS, and builds all five targets.

## Not tested yet

- Two or more real machines at once, and pulling a real network cable
- The agent on real macOS and Linux machines with Ollama
- Gemini and Groq with real keys
- `gemma3:4b` through workpool: it needs about 5.4 GB of free RAM, more than the 8 GB test PC has
- The autostart instructions in docs/INSTALL.md

## Next

1. Join the 16 GB laptop, run `bench/run.py --config workpool`, and kill its agent halfway. Steps: [HANDOVER.md](HANDOVER.md).
2. Add free-tier keys and run `--config cloud-only`.
3. Tag `v0.1.0` to publish binaries.
4. Choose a licence. Without one, others may read the code but not reuse it.
