# Install

You run **one coordinator** and **one agent per worker**. A machine can be both.

## Get the programs

With [Go 1.27+](https://go.dev/dl/):

```sh
go install github.com/JoanathanPS/swindle/cmd/workpool-server@latest
go install github.com/JoanathanPS/swindle/cmd/workpool-agent@latest
```

Without Go on the worker: run `./scripts/build.sh` on any machine that has it. `dist/` then holds a single file per program
for Windows, macOS and Linux. Copy the right `workpool-agent` file over and rename it if you like. On macOS, clear the
download mark with `xattr -d com.apple.quarantine workpool-agent`, because the files are not signed.

## Prepare a worker

1. Install [Ollama](https://ollama.com/download).
2. Pull models that fit. The coordinator only uses a model when its RAM need **plus a 1 GB margin** is free.

   | Model | Used for | Free RAM needed |
   |---|---|---|
   | `embeddinggemma` | embeddings | about 2.7 GB |
   | `llama3.2:3b` | chat, summaries, cited answers | about 3.6 GB |
   | `gemma3:4b` | all of these, plus flashcards and quizzes | about 5.4 GB |

   An 8 GB PC usually manages the first two. Use a 16 GB machine for `gemma3:4b`. You can lower the margin with
   `workpool-server serve --ram-margin-mb 500`, at the risk of the machine becoming slow.

3. On small machines set `OLLAMA_CONTEXT_LENGTH=4096` for Ollama. A larger context needs more RAM.
4. An old graphics card can make Ollama much slower. If `ollama ps` shows a small GPU share, start Ollama with `OLLAMA_VULKAN=0` and
   `GGML_VK_VISIBLE_DEVICES=-1` and compare.
5. Leave Ollama on `127.0.0.1`. The agent refuses to start if other machines can reach it.

## Let other machines reach the coordinator

By default the coordinator only answers on its own machine. Choose one way to change that.

**Tailscale (recommended).** Nothing is exposed to the internet or your LAN, and traffic is encrypted. With Tailscale and its
HTTPS certificates enabled, on the coordinator:

```sh
workpool-server serve
tailscale serve --bg 8090
```

Workers then join `https://<machine>.<tailnet>.ts.net`.

**A domain and Caddy.** For workers on other networks. This puts the coordinator on the internet, so read
[SECURITY.md](SECURITY.md) first. Caddy gets the certificate itself:

```sh
workpool-server serve
caddy reverse-proxy --from pool.example.com --to 127.0.0.1:8090
```

**Your own certificate.**

```sh
workpool-server serve --listen 0.0.0.0:8090 --allow-lan --tls-cert cert.pem --tls-key key.pem
```

**Plain HTTP on a home network.** Anyone on the network can read the traffic, including keys. Only for a quick test:

```sh
workpool-server serve --listen 0.0.0.0:8090 --allow-lan
```

The coordinator's firewall must allow the port. Workers need no firewall change in any of these cases.

## Join a worker

Press "Add worker" in the dashboard, or run `workpool-server token create`. A token works once and expires after 24 hours.
On the worker:

```sh
workpool-agent join --server https://pool.example.com --token wpj_...
workpool-agent status
workpool-agent run
```

`status` checks the coordinator, Ollama, the models and free RAM, and prints where the config file is.

## Start automatically

**Windows**, for the current user at logon. Use the real path of the program:

```powershell
schtasks /Create /TN workpool-agent /SC ONLOGON /TR "C:\Tools\workpool-agent.exe run"
```

Remove it with `schtasks /Delete /TN workpool-agent`.

**Linux**, as a user service in `~/.config/systemd/user/workpool-agent.service`:

```ini
[Unit]
Description=workpool agent
After=network-online.target

[Service]
ExecStart=%h/go/bin/workpool-agent run
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
```

```sh
systemctl --user enable --now workpool-agent
loginctl enable-linger "$USER"   # keep it running while logged out
```

**macOS**, in `~/Library/LaunchAgents/workpool.agent.plist`. Use the real path of the program:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>workpool.agent</string>
  <key>ProgramArguments</key><array><string>/Users/you/go/bin/workpool-agent</string><string>run</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
</dict></plist>
```

```sh
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/workpool.agent.plist
```

A sleeping laptop does no work. Its job moves to another worker and it reconnects when it wakes up.

## Turn on cloud overflow (optional)

Copy `.env.example` to `.env`, add a free-tier key, and start with `workpool-server serve --env-file .env`. Use an account
without billing so that nothing can be charged. Read what this means for privacy in [SECURITY.md](SECURITY.md).

## When something does not work

| You see | Do this |
|---|---|
| `Ollama is not answering` | Start Ollama. The agent picks it up by itself |
| `... needs 5.4 GB free RAM` | Close programs, use a smaller model or a bigger machine |
| `no local model passed the tests for task` | Add the model to the policy file, or turn on cloud overflow |
| `no worker is connected` | Run `workpool-agent status` on the worker |
| The agent stops with "rejected" | The worker was revoked. Join again with a new token and `--force` |
