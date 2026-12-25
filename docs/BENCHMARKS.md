# Benchmarks

`bench/run.py` sends 50 mixed study jobs (10 summaries, 10 flashcard sets, 8 quizzes, 8 cited answers, 8 embedding batches,
5 chats, 1 Python task) and checks every answer by code. The checks decide format and a few facts. They do not judge how
good an answer is.

## Results

### Laptop and PC as one pool, real models (2026-12-25)

| Machine | Hardware | Models |
|---|---|---|
| laptop | Ryzen 3 4300U, 4 cores, 16 GB RAM (about 7 GB free), Windows 11, Ollama 0.40.26 | gemma3:4b, llama3.2:3b, embeddinggemma |
| pc | i5-10400F, 6 cores, 8 GB RAM (about 4 GB free), Windows 10, Ollama 0.33.3 | the same, but gemma3:4b does not fit |

CPU only, context 4096, prompt cache off, cloud off. The coordinator ran on the PC and the laptop reached it through an SSH tunnel.

| Run | Final state | Passed | Retried | Run time p50 / p95 | With queue p50 / p95 | Whole run |
|---|---|---|---|---|---|---|
| Both workers | 50 of 50 | 49 | 0 | 20.1 / 60.0 s | 188 / 806 s | 922 s |
| Laptop's agent killed after 60 s, back 2 minutes later | 50 of 50 | 49 | 1 | 20.0 / 64.0 s | 206 / 973 s | 1,086 s |

The missing job is the Python task in every run: no local model is allowed to do it, so it is refused at once.

| Task | Jobs | Passed | Served by | Model | Median time | Slowest |
|---|---|---|---|---|---|---|
| Summary | 9 | 9 | pc | llama3.2:3b | 21 s | 30 s |
| Summary | 1 | 1 | laptop | llama3.2:3b | 36 s | 36 s |
| Cited answer or "not in the material" | 8 | 8 | pc | llama3.2:3b | 11 s | 19 s |
| Chat | 5 | 5 | pc | llama3.2:3b | 1.8 s | 3.7 s |
| Embedding batch (5 texts) | 8 | 8 | pc | embeddinggemma | 2.3 s | 2.4 s |
| Flashcards | 10 | 10 | laptop | gemma3:4b | 47 s | 72 s |
| Quiz | 8 | 8 | laptop | gemma3:4b | 48 s | 64 s |

The table is the run with both workers. Everything except flashcards and quizzes was done after 304 s. The rest of the time the PC
had nothing left that fits in its RAM, so the laptop sets the length of the run.

**Kill test with real models.** The laptop's agent was killed in the middle of a flashcard job. The coordinator noticed within seconds and
put the job back in the queue. While the laptop was away the PC finished 17 jobs. The agent was started again after 2 minutes,
reconnected and got a job at once. The interrupted job succeeded on its second attempt, 356 s after it was sent.

**What the first run found.** An earlier run of the same jobs took 945 s (49 passed, 0 retried), with two problems that are gone in the runs above:

- The PC stayed idle for 5 minutes next to a full queue. The scheduler trusted the size Ollama reports for a loaded model (642 MB for
  embeddinggemma) instead of what its process holds (1,178 MB), so it believed that unloading it would not make enough room. Fixed.
- Ollama on the PC used an old GeForce GT 710 through Vulkan for 4 of 29 layers. That read prompts at 7.6 tokens/s, against 97.9 on
  the CPU alone. A second run with this setup also got two empty answers from the PC and was cancelled after 16 finished jobs. How to
  turn such a GPU off is in [INSTALL.md](INSTALL.md).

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

Cloud-only, more than two machines, and a pulled network cable.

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
