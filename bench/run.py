"""Send 50 study jobs to a running workpool and score the answers. Python standard library only.

  python bench/run.py --key wp_... --config pc-only
  python bench/run.py --key wp_... --config workpool --kill-pid 1234 --kill-after 30
  python bench/run.py --report

--config is only the label of the run. What it measures depends on how the coordinator is set up:
see docs/BENCHMARKS.md. Results go to bench/out/ as CSV, JSON and a markdown table.
"""
import argparse
import csv
import json
import os
import random
import signal
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

import tasks

OUT = Path(__file__).parent / "out"
FINAL = ("succeeded", "failed", "cancelled")


def call(a, method, path, body=None):
    req = urllib.request.Request(a.url.rstrip("/") + path, json.dumps(body).encode() if body is not None else None,
                                 {"Authorization": "Bearer " + a.key, "Content-Type": "application/json"}, method=method)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        raise SystemExit(f"{method} {path}: HTTP {e.code} {e.read().decode(errors='replace')[:300]}")


def percentile(values, p):
    if not values:
        return None
    v = sorted(values)
    return v[max(0, -(-len(v) * p // 100) - 1)]


def run(a):
    jobs = tasks.jobs()
    random.Random(1).shuffle(jobs)  # the same mixed order every time
    if a.limit:
        jobs = jobs[:a.limit]
    if a.kill_pid:
        def kill():
            print(f"  killing process {a.kill_pid}")
            os.kill(a.kill_pid, signal.SIGTERM)
        t = threading.Timer(a.kill_after, kill)
        t.daemon = True
        t.start()
    start, sent = time.time(), {}
    for name, task, prompt, check, expect in jobs:
        if prompt is None:
            body = {"type": "embeddings", "request": {"model": "auto", "input": tasks.PASSAGES}}
        else:
            body = {"type": "chat", "request": {"model": "auto", "temperature": 0, "seed": 1, "max_tokens": 1200, "messages": [
                {"role": "system", "content": tasks.SYSTEM}, {"role": "user", "content": prompt}]}}
        body["task"] = task
        if expect:
            body["expect"] = expect
        sent[call(a, "POST", "/v1/jobs", body)["id"]] = (name, task, check)
    rows, left, deadline = [], set(sent), start + a.timeout
    while left and time.time() < deadline:
        time.sleep(a.poll)
        for i in list(left):
            j = call(a, "GET", "/v1/jobs/" + i)
            if j["status"] not in FINAL:
                continue
            left.discard(i)
            name, task, check = sent[i]
            passed, checks = False, {}
            if j["status"] == "succeeded":
                out = j["result"] if j["type"] == "embeddings" else j["result"]["choices"][0]["message"].get("content") or ""
                checks, _ = check(out)
                passed = all(checks.values())
            tries = j.get("attempts") or []
            rows.append({
                "config": a.config, "job": name, "task": task, "status": j["status"], "passed": passed,
                "failed_checks": " ".join(k for k, v in checks.items() if not v),
                "served_by": j.get("served_by", ""), "model": j.get("served_model", ""), "attempts": len(tries),
                "cloud_calls": sum(1 for t in tries if t.get("provider")),
                "total_s": round((j["finished_at_ms"] - j["created_at_ms"]) / 1000, 2),
                "run_s": round((j["finished_at_ms"] - (tries[-1]["started_at_ms"] if tries else j["finished_at_ms"])) / 1000, 2),
                "error": (j.get("error") or {}).get("message", "")})
            print(f"  {len(rows)}/{len(jobs)} {name}: {j['status']}{'' if passed else ', check failed'}, {j.get('served_by', '')}", flush=True)
    for i in left:
        rows.append({"config": a.config, "job": sent[i][0], "task": sent[i][1], "status": "unfinished", "passed": False,
                     "failed_checks": "", "served_by": "", "model": "", "attempts": 0, "cloud_calls": 0, "total_s": "",
                     "run_s": "", "error": f"not finished after {a.timeout} s"})
    ok = [r for r in rows if r["status"] == "succeeded"]
    summary = {"config": a.config, "chaos": bool(a.kill_pid), "simulated": a.simulated, "jobs": len(rows),
               "reached_final": sum(r["status"] in FINAL for r in rows), "succeeded": len(ok),
               "passed": sum(r["passed"] for r in rows), "retried": sum(r["attempts"] > 1 for r in rows),
               "run_p50_s": percentile([r["run_s"] for r in ok], 50), "run_p95_s": percentile([r["run_s"] for r in ok], 95),
               "total_p50_s": percentile([r["total_s"] for r in ok], 50), "total_p95_s": percentile([r["total_s"] for r in ok], 95),
               "cloud_calls": sum(r["cloud_calls"] for r in rows), "wall_s": round(time.time() - start, 1),
               "date": time.strftime("%Y-%m-%d")}
    OUT.mkdir(exist_ok=True)
    base = OUT / (a.config + ("-chaos" if a.kill_pid else "") + ("-simulated" if a.simulated else ""))
    with open(f"{base}.csv", "w", newline="", encoding="utf-8") as f:
        w = csv.DictWriter(f, rows[0])
        w.writeheader()
        w.writerows(rows)
    Path(f"{base}.json").write_text(json.dumps(summary, indent=1), encoding="utf-8")
    print(table([summary]))
    return len(left)


def table(items):
    lines = ["| Config | Jobs | Reached a final state | Succeeded | Passed checks | Retried | Run time p50 / p95 | With queue p50 / p95 | Cloud calls | Whole run |",
             "|---|---|---|---|---|---|---|---|---|---|"]
    for s in items:
        label = s["config"] + (", worker killed" if s["chaos"] else "") + (" (SIMULATED models)" if s["simulated"] else "")
        lines.append(f"| {label} | {s['jobs']} | {s['reached_final']} | {s['succeeded']} | {s['passed']} | {s['retried']} | "
                     f"{s['run_p50_s']} / {s['run_p95_s']} s | {s['total_p50_s']} / {s['total_p95_s']} s | {s['cloud_calls']} | {s['wall_s']} s |")
    return "\n".join(lines)


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--url", default="http://127.0.0.1:8090")
    ap.add_argument("--key", default=os.environ.get("WORKPOOL_API_KEY"))
    ap.add_argument("--config", default="workpool", help="label of this run, for example cloud-only, pc-only or workpool")
    ap.add_argument("--timeout", type=float, default=7200, help="give up after this many seconds")
    ap.add_argument("--poll", type=float, default=1)
    ap.add_argument("--limit", type=int, default=0, help="send only the first N jobs of the mix")
    ap.add_argument("--kill-pid", type=int, default=0, help="chaos test: kill this process (a workpool-agent) during the run")
    ap.add_argument("--kill-after", type=float, default=30)
    ap.add_argument("--simulated", action="store_true", help="mark the results as coming from fake-ollama")
    ap.add_argument("--report", action="store_true", help="print one table of all saved runs")
    a = ap.parse_args()
    if a.report:
        print(table([json.loads(p.read_text(encoding="utf-8")) for p in sorted(OUT.glob("*.json"))]))
        sys.exit()
    if not a.key:
        ap.error("pass --key or set WORKPOOL_API_KEY")
    sys.exit(1 if run(a) else 0)
