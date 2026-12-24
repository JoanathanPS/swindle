# Decisions

Short records: what was decided, why, and what else was considered.

1. **One mutex and an in-memory queue, mirrored to SQLite.** Every step is short and pools are small. A lock-free or
   database-driven queue would be harder to get right for no visible gain.
2. **The agent always streams from Ollama.** Token progress proves the model is alive. A plain "still running" signal
   would keep a hung job's lease alive forever.
3. **Ollama's `/v1` endpoints instead of `/api/chat`.** Requests and chunks pass through unchanged, so tools, images and
   JSON mode work without translation. Cost: the context size must be set in Ollama (`OLLAMA_CONTEXT_LENGTH`).
4. **A live request may wait 20 s for a busy worker** (`--live-wait`) when the cloud is off. The plan said 503 at once, but
   with one PC the second of two parallel requests would always fail. If no worker could ever take it, it still fails at once.
5. **Embeddings never use the cloud, and `auto` always means the same embedding model.** Vectors from different models
   cannot be compared, so silent switching would corrupt a search index.
6. **Cloud keys use `WORKPOOL_`-prefixed names.** A `GEMINI_API_KEY` set for another program must not switch the cloud on.
7. **Low daily caps by default (Groq 100, Gemini 20).** Published free limits changed often and disagreed with each other in
   December 2026. The cap is counted before the call, so a crash can waste quota but never exceed it.
8. **`X-Workpool-Local-Only: true`** (or `local_only` on jobs) keeps one request away from the cloud. Added for privacy.
9. **Pass rates come from measurements, not from the first plan.** llama3.2:3b is allowed for summaries and citations because
   it passed every run. gemma3:4b is rated 0.5 for citations: it cited correctly but never admitted when an answer was missing.
10. **A worker that errors is paused** (5 s, doubling to 5 min), and a job avoids a worker that failed it. Otherwise a
    machine with a broken Ollama fails instantly, always looks idle and burns through the whole queue.
11. **RAM of idle models counts as available**, and the agent unloads them first. The agent also stops a job when free RAM
    stays under 150 MB, so the owner's machine does not lock up.
12. **A lost connection cancels the job on the worker.** Resuming would save work on flaky networks but needs result
    hand-over after a reconnect. Not worth it yet.
13. **Restarts of the coordinator do not count as failed attempts.** The worker did nothing wrong.
14. **One code fence around JSON is removed before validation.** Small models add it to otherwise correct answers.
15. **Prompts of async jobs are stored until the job ends, results for 7 days.** Restart recovery needs the prompt. Live
    requests are never stored.
16. **The agent refuses plain HTTP to public addresses** and checks whether Ollama can be reached from the network.
17. **Credentials are hashed with SHA-256.** They are 256-bit random values, so a slow password hash adds nothing.
18. **`GOTOOLCHAIN` and dependencies:** pure-Go SQLite (`modernc.org/sqlite`) keeps the binaries static and easy to cross-compile.
