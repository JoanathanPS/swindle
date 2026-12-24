# Security

## What protects what

| Part | Protection |
|---|---|
| Coordinator | Listens on `127.0.0.1` unless you pass `--allow-lan`. Supports TLS |
| Apps | API key. An app only sees its own jobs |
| Dashboard and `/metrics` | Admin key, separate from API keys |
| Workers | Single-use join token (24 h), exchanged for a credential that you can revoke at any time |
| Ollama | Must stay on loopback. The agent checks this at start and refuses otherwise (`--unsafe-ollama` overrides) |
| Stored secrets | Only SHA-256 hashes of 256-bit random values. A lost key cannot be recovered, only replaced |

The agent refuses plain `http://` to a public address, because its credential and all prompts would travel unencrypted.
On private networks it only warns.

## Things to know before you rely on it

- **Workers see the prompts they process, in plain text.** So does anyone with administrator access to that machine. Only join
  machines you trust with the data.
- **A worker can return anything.** Output checks catch a wrong format, not a wrong or malicious answer.
- **Whoever holds the database file can read queued prompts and stored results.** Prompts of async jobs are deleted when the job
  ends, results after 7 days (`--retention`). Live chats are never stored.
- **Plain HTTP on a LAN can be read by others on that network**, keys included. Use Tailscale or HTTPS.
- **There is no rate limit.** If you put the coordinator on the internet, place a proxy with rate limiting in front, and
  consider blocking `/admin` and `/metrics` there.
- **This has not had an outside security audit.**

## Cloud overflow

Off unless `WORKPOOL_GROQ_API_KEY` or `WORKPOOL_GEMINI_API_KEY` is set. When on:

- Prompts of overflow requests go to that company. **Google may use content sent on Gemini's free tier to improve its
  products** ([terms](https://ai.google.dev/gemini-api/docs/pricing)), so do not send private text there.
- `X-Workpool-Local-Only: true`, or `"local_only": true` in a job, keeps a request away from the cloud.
- Embeddings are never sent to the cloud.
- A daily request cap per provider is stored in the database and survives restarts. workpool cannot see your billing, so use an
  account without a payment method.

## Logs

Logs hold job IDs, task names, models, machine names, timings and error messages. Prompts and outputs are only logged with
`--debug-log-content`, which prints a warning. Error text from Ollama and cloud providers is passed on as it is.

## Reporting a problem

Please use GitHub's private reporting ("Security", then "Report a vulnerability") if it is available, and do not include
real keys or prompts.
