"""Check a running workpool with the official OpenAI Python client.

  pip install openai
  python bench/check_openai.py --url http://127.0.0.1:8090 --key wp_...

Tests a chat, a streamed chat and embeddings. Use --skip-chat when there is not enough free RAM for a chat model.
"""
import argparse
import os
import time

from openai import OpenAI

ap = argparse.ArgumentParser()
ap.add_argument("--url", default="http://127.0.0.1:8090")
ap.add_argument("--key", default=os.environ.get("WORKPOOL_API_KEY"))
ap.add_argument("--model", default="auto")
ap.add_argument("--skip-chat", action="store_true")
a = ap.parse_args()
if not a.key:
    ap.error("pass --key or set WORKPOOL_API_KEY")

client = OpenAI(base_url=a.url.rstrip("/") + "/v1", api_key=a.key, timeout=600, max_retries=0)
print("models:", ", ".join(m.id for m in client.models.list()))
messages = [{"role": "user", "content": "Reply with one short sentence about tea."}]

if not a.skip_chat:
    t = time.perf_counter()
    raw = client.chat.completions.with_raw_response.create(model=a.model, messages=messages, max_tokens=60)
    r = raw.parse()
    assert r.choices[0].message.content, "empty answer"
    print(f"chat: ok, {time.perf_counter() - t:.1f}s on {raw.headers['x-workpool-served-by']} with {r.model}, {r.usage.completion_tokens} tokens")

    t, first, text = time.perf_counter(), None, ""
    for chunk in client.chat.completions.create(model=a.model, messages=messages, max_tokens=60, stream=True):
        if chunk.choices and chunk.choices[0].delta.content:
            first = first or time.perf_counter() - t
            text += chunk.choices[0].delta.content
    assert text and first, "no streamed text"
    print(f"stream: ok, first token after {first:.1f}s, {time.perf_counter() - t:.1f}s in all")

t = time.perf_counter()
e = client.embeddings.create(model="auto", input=["cells need energy", "plants make sugar from light"])
assert len(e.data) == 2 and len(e.data[0].embedding) == len(e.data[1].embedding) > 0, "bad embeddings"
print(f"embeddings: ok, {time.perf_counter() - t:.1f}s, {len(e.data[0].embedding)} numbers per vector")
