"use strict";
const $ = (id) => document.getElementById(id);
const KEY = "workpool-admin-key";
let key = sessionStorage.getItem(KEY) || "";
let state = null;
let timer = 0;

// Everything is built with text nodes, because worker names and errors come from other machines.
function el(tag, props = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k === "class") e.className = v;
    else if (k === "data") Object.assign(e.dataset, v);
    else e[k] = v;
  }
  e.append(...children.filter((c) => c !== null && c !== undefined && c !== ""));
  return e;
}

async function api(method, path, body) {
  const res = await fetch("/admin/api/" + path, {
    method,
    headers: { Authorization: "Bearer " + key, ...(body ? { "Content-Type": "application/json" } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (res.status === 204) return null;
  const data = await res.json().catch(() => null);
  if (!res.ok) throw Object.assign(new Error(data?.error?.message || "HTTP " + res.status), { status: res.status });
  return data;
}

const gb = (b) => (b / 2 ** 30).toFixed(1) + " GB";
function duration(ms) {
  if (ms < 1000) return Math.max(0, Math.round(ms)) + " ms";
  if (ms < 60000) return (ms / 1000).toFixed(1) + " s";
  if (ms < 3600000) return Math.floor(ms / 60000) + " min " + Math.round((ms % 60000) / 1000) + " s";
  return (ms / 3600000).toFixed(1) + " h";
}
const time = (ms) => new Date(ms).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });

// Redraw only what changed, so polling does not steal focus or text selection.
const drawn = {};
function draw(id, data, build) {
  const sig = JSON.stringify(data);
  if (drawn[id] === sig) return;
  drawn[id] = sig;
  const box = $(id);
  const focus = box.contains(document.activeElement) ? document.activeElement.dataset.key : null;
  box.replaceChildren(...[build(data)].flat());
  if (focus) box.querySelector(`[data-key="${CSS.escape(focus)}"]`)?.focus();
}

function workerState(w) {
  if (!w.connected) return ["offline", "muted", w.last_seen_at ? "last seen " + time(w.last_seen_at) : "never connected"];
  if (!w.ollama_up) return ["not ready", "bad", w.ollama_error || "Ollama is not answering"];
  if (w.paused_until) return ["paused", "warn", "after repeated errors"];
  if (w.running) return ["working", "good", w.running + (w.running === 1 ? " job" : " jobs")];
  return ["idle", "good", ""];
}

function workerCard(w) {
  const [label, tone, note] = workerState(w);
  const ram = el("div");
  if (w.connected && w.total_ram) {
    const used = el("div");
    used.style.width = (100 * (1 - w.free_ram / w.total_ram)).toFixed(1) + "%";
    ram.append(el("div", { class: "ram" }, used), el("p", {}, `${gb(w.free_ram)} free of ${gb(w.total_ram)}`));
  } else if (w.total_ram) ram.append(el("p", { class: "muted" }, gb(w.total_ram) + " RAM"));
  const s = w.stats;
  if (s.succeeded || s.failed) {
    ram.append(el("p", { class: "muted" }, `${s.succeeded} done, ${s.failed} failed` + (s.avg_ms ? `, ${duration(s.avg_ms)} on average` : "")));
  }
  const models = w.models.map((m) => el("li", {}, m.name,
    m.loaded_bytes ? el("span", { class: "good" }, "loaded") : null,
    m.output_tps ? el("span", { class: "muted" }, m.output_tps.toFixed(1) + " tok/s") : null));
  return el("article", { class: "worker" + (w.connected ? "" : " off") },
    el("div", {}, el("h3", {}, w.name), el("p", {}, el("span", { class: "state " + tone }, label), note ? " " + note : ""),
      w.os ? el("p", { class: "muted" }, `${w.os}/${w.arch}` + (w.cpu_cores ? `, ${w.cpu_cores} cores` : "")) : null),
    ram,
    models.length ? el("ul", { class: "models" }, ...models) : el("p", { class: "muted" }, w.connected ? "No models" : ""),
    el("button", { type: "button", class: "danger", ariaLabel: "Revoke " + w.name, data: { key: "w" + w.id }, onclick: () => revokeWorker(w) }, "Revoke"));
}

const tones = { succeeded: "good", failed: "bad", running: "", queued: "warn", cancelled: "muted" };
function jobRow(j) {
  const took = j.finished_at_ms ? duration(j.finished_at_ms - j.created_at_ms) : "";
  return el("tr", {},
    el("td", {}, el("button", { type: "button", class: "link", data: { key: j.id }, onclick: () => showJob(j.id) }, time(j.created_at_ms))),
    el("td", {}, j.task, j.live ? el("span", { class: "muted" }, " live") : null),
    el("td", { class: "state " + tones[j.status] }, j.status),
    el("td", {}, j.served_by || ""),
    el("td", {}, j.served_model || j.model),
    el("td", { class: "num" }, took),
    el("td", { class: "why muted" }, j.error?.message || j.waiting_for || ""));
}

function table(heads, rows) {
  return el("table", {}, el("thead", {}, el("tr", {}, ...heads.map((h) => el("th", { scope: "col", class: h === "Took" || h === "Used" ? "num" : "" }, h)))), el("tbody", {}, ...rows));
}

function render(s) {
  const on = s.workers.filter((w) => w.connected).length;
  $("summary").textContent = `${on} of ${s.workers.length} workers connected, ${s.counts.running || 0} running, ${s.counts.queued || 0} queued`;
  $("counts").textContent = `${s.counts.succeeded || 0} succeeded, ${s.counts.failed || 0} failed, ${s.counts.cancelled || 0} cancelled in total`;
  draw("workers", s.workers.map(({ heartbeat_at, last_seen_at, ...w }) => (w.connected ? w : { ...w, last_seen_at })), (ws) =>
    ws.length ? ws.map(workerCard) : [el("p", { class: "empty" }, "No workers yet. Choose \"Add worker\" to connect the first machine.")]);
  draw("jobs", s.jobs, (js) => js.length ? table(["Created", "Task", "Status", "Served by", "Model", "Took", "Details"], js.map(jobRow))
    : el("p", { class: "empty" }, "No jobs yet."));
  const used = Object.fromEntries((s.cloud_usage || []).filter((u) => u.day === s.today).map((u) => [u.provider, u.requests]));
  draw("cloud", s.cloud.map((p) => ({ ...p, used: used[p.name] || 0 })), (ps) => ps.length
    ? table(["Provider", "Model", "Used"], ps.map((p) => el("tr", {}, el("td", {}, p.name), el("td", {}, p.model), el("td", { class: "num" }, `${p.used} of ${p.daily_limit}`))))
    : el("p", { class: "empty" }, "Off. Everything stays on your machines."));
  draw("keys", s.keys.filter((k) => !k.revoked_at), (ks) => ks.length
    ? table(["Name", "Last used", ""], ks.map((k) => el("tr", {}, el("td", {}, k.name), el("td", {}, k.last_used_at ? time(k.last_used_at) : "never"),
      el("td", { class: "num" }, el("button", { type: "button", class: "danger", ariaLabel: "Revoke " + k.name, data: { key: k.id }, onclick: () => revokeKey(k) }, "Revoke")))))
    : el("p", { class: "empty" }, "No API keys. Apps need one to connect."));
}

// Shows a dialog and resolves with the value of the button pressed, or "" if dismissed.
function ask(title, body, buttons) {
  const d = $("dialog");
  $("dialog-title").textContent = title;
  $("dialog-body").replaceChildren(...[body].flat());
  $("dialog-actions").replaceChildren(...buttons.map(([value, text, cls, focus]) => el("button", { value, class: cls || "", autofocus: !!focus }, text)));
  d.returnValue = "";
  if (!d.open) d.showModal();
  return new Promise((done) => d.addEventListener("close", () => { const v = d.returnValue; d.returnValue = ""; done(v); }, { once: true }));
}
const CLOSE = [["", "Close", "", true]];

async function act(fn) {
  try {
    await fn();
  } catch (e) {
    if (e.status === 401) return logout("The admin key is no longer valid.");
    await ask("That did not work", el("p", { class: "error" }, e.message), CLOSE);
  }
  refresh();
}

const revokeWorker = (w) => act(async () => {
  const ok = await ask(`Revoke ${w.name}?`, el("p", {}, "It is disconnected now and its running job moves to another worker. To use the machine again, join it with a new token."),
    [["", "Keep", "", true], ["yes", "Revoke", "danger"]]);
  if (ok) await api("DELETE", "workers/" + w.id);
});
const revokeKey = (k) => act(async () => {
  const ok = await ask(`Revoke ${k.name}?`, el("p", {}, "Apps that use this key stop working at once."), [["", "Keep", "", true], ["yes", "Revoke", "danger"]]);
  if (ok) await api("DELETE", "keys/" + k.id);
});

const showJob = (id) => act(async () => {
  const j = await api("GET", "jobs/" + id);
  const names = state.worker_names;
  const attempts = (j.attempts || []).map((a) => el("li", {},
    `${names[a.worker_id] || a.provider || a.worker_id}, ${a.model}: `, el("span", { class: "state " + (tones[a.status] || "") }, a.status),
    a.total_ms ? ` in ${duration(a.total_ms)}` : "", a.ttft_ms ? `, first token after ${duration(a.ttft_ms)}` : "", a.output_tokens ? `, ${a.output_tokens} tokens` : "",
    a.error ? el("div", { class: "muted" }, a.error) : null));
  const live = j.status === "queued" || j.status === "running";
  const choice = await ask(`${j.task} job: ${j.status}`, [
    el("p", {}, el("code", {}, j.id)),
    j.waiting_for ? el("p", {}, "Waiting: " + j.waiting_for) : "",
    j.error ? el("p", { class: "error" }, j.error.message) : "",
    attempts.length ? el("ol", { class: "attempts" }, ...attempts) : el("p", { class: "muted" }, "No attempts yet."),
    el("p", { class: "muted" }, "Prompts and answers are never shown here."),
  ], live ? [["", "Close", "", true], ["cancel", "Cancel job", "danger"]] : CLOSE);
  if (choice === "cancel") await api("DELETE", "jobs/" + id);
});

$("add-worker").onclick = () => act(async () => {
  const t = await api("POST", "tokens");
  const local = ["localhost", "127.0.0.1", "[::1]"].includes(location.hostname);
  await ask("Add a worker", [
    el("p", {}, "On the new machine, install Ollama and workpool-agent. Then run these two commands:"),
    el("code", { class: "secret" }, `workpool-agent join --server ${location.origin} --token ${t.token}`),
    el("p", {}, el("code", {}, "workpool-agent run")),
    el("p", { class: "muted" }, "The token works once and expires after 24 hours."),
    local ? el("p", { class: "warn" }, "This address only works on the coordinator's own machine. For other machines, use an address they can reach (see docs/INSTALL.md).") : "",
  ], CLOSE);
});
$("add-key").onclick = () => act(async () => {
  const input = el("input", { id: "key-name", maxLength: 64, value: "", autofocus: true });
  input.setAttribute("form", "dialog-actions"); // so that Enter creates the key
  const ok = await ask("New API key", [el("label", { htmlFor: "key-name" }, "Name of the app that will use it"), input], [["yes", "Create", "primary"], ["", "Cancel"]]);
  if (!ok) return;
  const k = await api("POST", "keys", { name: input.value.trim() || "app" });
  await ask(`Key for ${k.name}`, [el("p", {}, "Copy it now. It is not shown again."), el("code", { class: "secret" }, k.key)], CLOSE);
});

function show(loggedIn) {
  $("login").hidden = loggedIn;
  $("app").hidden = $("logout").hidden = !loggedIn;
}
function logout(message = "") {
  clearTimeout(timer);
  key = "";
  sessionStorage.removeItem(KEY);
  $("summary").textContent = "";
  $("login-error").textContent = message;
  show(false);
  $("admin-key").focus();
}
$("logout").onclick = () => logout();

async function refresh() {
  clearTimeout(timer);
  try {
    state = await api("GET", "state");
    if ($("problem").textContent) $("problem").textContent = "";
    show(true);
    render(state);
  } catch (e) {
    if (e.status === 401) return logout("That admin key is wrong.");
    show(true);
    const text = "The coordinator does not answer. What you see may be out of date.";
    if ($("problem").textContent !== text) $("problem").textContent = text; // announce it once
  }
  timer = setTimeout(refresh, document.hidden ? 15000 : 2000);
}
document.addEventListener("visibilitychange", () => { if (!document.hidden && key) refresh(); });

$("login-form").onsubmit = (e) => {
  e.preventDefault();
  key = $("admin-key").value.trim();
  sessionStorage.setItem(KEY, key);
  $("admin-key").value = "";
  $("login-error").textContent = "";
  refresh();
};

if (key) refresh();
else logout();
