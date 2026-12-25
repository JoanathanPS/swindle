# Handover: continue on the laptop

For whoever continues this work in a new chat or terminal **on the laptop**. Read [STATUS.md](STATUS.md) first, then this file.

## Where things stand

- The coordinator, agent, dashboard, cloud overflow, benchmark and CI are built and tested.
- It ran with real models on one PC (8 GB RAM). 31 of 31 jobs that fit passed. See [docs/BENCHMARKS.md](docs/BENCHMARKS.md).
- `gemma3:4b` (flashcards, quizzes) needs about 5.4 GB of free RAM and does not fit on the PC. The 16 GB laptop runs it.
- **Done on 2026-12-25:** laptop and PC work as one pool, and jobs survive when the laptop's agent is killed. The steps below
  repeat that.

## Set-up

```mermaid
flowchart LR
  subgraph laptop[Laptop, you are here]
    ag[workpool-agent] --> ol[Ollama]
  end
  subgraph pc[PC]
    co[workpool-server] ~~~ pa[workpool-agent + Ollama]
  end
  ag -->|127.0.0.1:8090 through the SSH tunnel| co
  pa --> co
```

The laptop can already log in to the PC with SSH. The tunnel uses that login, so the coordinator stays on `127.0.0.1` and no
port is opened. In the commands below, `USER@PC` is that login and `REPO` is the folder of this repository on the PC. The owner
gives you both. The PC runs Windows and its SSH shell is PowerShell.

## Steps

Keep terminals 1 and 2 open. If one closes, the pool stops.

**1. Coordinator and tunnel** (laptop, terminal 1). The first start prints the admin key for the dashboard. The owner should
save it in a password manager.

```sh
ssh -t -L 8090:127.0.0.1:8090 USER@PC "REPO\bin\workpool-server.exe serve"
```

Check on the laptop: `curl http://127.0.0.1:8090/healthz` answers `ok`. The dashboard is at <http://127.0.0.1:8090/admin>.

**2. Models and agent** (laptop, terminal 2). Install [Ollama](https://ollama.com/download) and leave it on `127.0.0.1`.

```sh
ollama pull gemma3:4b
ollama pull llama3.2:3b
ollama pull embeddinggemma
```

Get the agent with `go install github.com/JoanathanPS/swindle/cmd/workpool-agent@latest`, or without Go copy the right file from
`REPO\dist` on the PC (`workpool-agent-windows-amd64.exe` or `workpool-agent-linux-amd64`) and rename it. Press "Add worker"
in the dashboard for a token, then:

```sh
workpool-agent join --server http://127.0.0.1:8090 --token wpj_... --name laptop
workpool-agent status
workpool-agent run
```

**3. First check.** Make an API key in the dashboard ("New key") and send one flashcard job. The dashboard should show it
served by `laptop` with `gemma3:4b`.

**4. PC as second worker** (over SSH, optional but needed for step 6). Start Ollama on the PC with `OLLAMA_VULKAN=0` and
`GGML_VK_VISIBLE_DEVICES=-1`, because its old graphics card makes it slower. Then join it the same way with `--name pc` and run its
agent there.

**5. Benchmark.** Needs Python 3.9+ and a clone of this repository on the laptop. Set `WORKPOOL_API_KEY` first.

```sh
python bench/run.py --config workpool
```

**6. Kill test.** Find the process ID of the laptop's agent, then:

```sh
python bench/run.py --config workpool --kill-pid 1234 --kill-after 60
```

Summaries, chats, citations and embeddings must move to the PC. Flashcards and quizzes can only run on the laptop, so they wait.
Start the agent again with `workpool-agent run` and they must finish too. Every job must reach a final state.

**7. Record it.** Put the numbers in `docs/BENCHMARKS.md`, tick the boxes in `TASKS.md`, update `STATUS.md`, commit and push.

## If something fails

| Problem | Look at |
|---|---|
| `healthz` does not answer | Is terminal 1 still open? Is port 8090 used by something else on the laptop? |
| Worker shows "not ready" | `workpool-agent status` on that machine |
| Job stays queued | The "Details" column in the dashboard names the reason |
| Port 8090 is in use on the PC | Without `-t`, programs started over SSH keep running when the connection ends. Reopen only the tunnel with `ssh -N -L 8090:127.0.0.1:8090 USER@PC`, or stop the old one there |
| Laptop goes offline | It went to sleep. The agent reconnects by itself once the tunnel is back |

More in [docs/INSTALL.md](docs/INSTALL.md).

## Rules for this repository

- Work on `main`. Small commits. Update STATUS.md and TASKS.md in the same commit as the change.
- Commit with the owner's configured git name and email, and never change them. If they are missing, stop and ask.
- No AI attribution or session links in commits, code or docs.
- Run `gofmt -l .`, `go vet ./...` and `go test ./...` before pushing. CI repeats them on three systems.
- Never commit keys, tokens or `.env`. Never log prompts or answers by default.
- Ask the owner before: anything that costs money, exposing anything to a network or the internet, deleting data.
- Ollama stays on `127.0.0.1` on every machine. Stop a model if free RAM falls below about 300 MB.

## After that

Real free-tier cloud keys, a tagged release (`v0.1.0`), a licence. These are the owner's decisions.
