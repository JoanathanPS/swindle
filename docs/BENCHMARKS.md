# Benchmarks

`bench/run.py` sends 50 mixed study jobs (10 summaries, 10 flashcard sets, 8 quizzes, 8 cited answers, 8 embedding batches,
5 chats, 1 Python task) and checks every answer by code. The checks decide format and a few facts. They do not judge how
good an answer is.

## Results

### One PC, real models (2026-12-25)

i5-10400F, 6 cores, 8 GB RAM (about 4 GB free), no GPU, Windows 10, context 4096, prompt cache off. One worker, cloud off.

| Task | Jobs | Passed | Model | Median time | Slowest |
|---|---|---|---|---|---|
| Summary | 10 | 10 | llama3.2:3b | 81 s | 137 s |
| Cited answer or "not in the material" | 8 | 8 | llama3.2:3b | 40 s | 71 s |
| Chat | 5 | 5 | llama3.2:3b | 4.7 s | 8.7 s |
| Embedding batch (5 texts) | 8 | 8 | embeddinggemma | 0.9 s | 4.4 s |
| Flashcards, quiz | 18 | 0, never started | gemma3:4b needs 5.4 GB free | | |
| Python | 1 | 0, refused at once | no local model is allowed to | | |

All 31 jobs that could run passed on the first attempt. The 18 blocked jobs stayed in the queue, and the operator cancelled them
once nothing else was left. All 50 were sent at once, so the last of them waited about 21 minutes.

Read this with care: the jobs reuse a few prompts at temperature 0, so 10 passes are not 10 independent tests.

### Chaos test with simulated models (2026-12-25)

Two agents on one PC against fake Ollama servers. One agent was killed after 3 seconds and never came back. All 50 jobs reached a
final state: 39 succeeded and 11 failed. The survivor was set up to always return broken JSON, which failed the 10 flashcard jobs
after two attempts each. The Python job had no allowed model. This shows that no job gets lost. It says nothing about quality or speed.

### Not measured yet

Cloud-only, several real machines, and a chaos test with real models.

## Run it yourself

Needs Python 3.9 or newer and nothing else. Create a key with `workpool-server key create bench` and put it in
`WORKPOOL_API_KEY`.

| Configuration | How to set up the coordinator |
|---|---|
| `pc-only` | One worker, no cloud keys |
| `cloud-only` | No worker connected, cloud keys set. Raise the daily caps only if your free quota allows: 50 jobs need more than the default Gemini cap |
| `workpool` | All workers connected, cloud keys set |

```sh
python bench/run.py --config workpool
python bench/run.py --report
```

For cloud-only runs start the coordinator with `--queue-timeout 1s`, otherwise each async job first waits 10 minutes for a
local worker. The 8 embedding batches never use the cloud, so they cannot succeed there.

**Chaos test.** Start one agent on the machine that runs the benchmark, find its process ID, and let the script kill it:

```sh
python bench/run.py --config workpool --kill-pid 1234 --kill-after 30
```

**Without real models**, `go run ./cmd/fake-ollama` imitates Ollama on port 11435. Join an agent with
`--ollama-url http://127.0.0.1:11435` and pass `--simulated` so that nobody mistakes the numbers for real ones.

Files in `bench/out/`: one CSV row per job and one JSON summary per run.

## Check the OpenAI client

```sh
pip install openai
python bench/check_openai.py --key wp_...
```
