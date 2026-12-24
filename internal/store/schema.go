package store

// migrations run in order. Never edit one that has shipped; add another.
var migrations = []string{`
CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE workers (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL,
  credential_hash TEXT NOT NULL UNIQUE,
  os              TEXT NOT NULL DEFAULT '',
  arch            TEXT NOT NULL DEFAULT '',
  cpu_cores       INTEGER NOT NULL DEFAULT 0,
  total_ram       INTEGER NOT NULL DEFAULT 0,
  agent_version   TEXT NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL,
  last_seen_at    INTEGER NOT NULL DEFAULT 0,
  revoked_at      INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE worker_models (
  worker_id  TEXT NOT NULL REFERENCES workers(id),
  model      TEXT NOT NULL,
  output_tps REAL NOT NULL DEFAULT 0,
  prompt_tps REAL NOT NULL DEFAULT 0,
  samples    INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (worker_id, model)
);
CREATE TABLE model_footprints (
  model      TEXT PRIMARY KEY,
  peak_ram   INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE api_keys (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  key_hash     TEXT NOT NULL UNIQUE,
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0,
  revoked_at   INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE worker_tokens (
  id         TEXT PRIMARY KEY,
  token_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER NOT NULL DEFAULT 0,
  worker_id  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE jobs (
  id               TEXT PRIMARY KEY,
  api_key_id       TEXT NOT NULL,
  live             INTEGER NOT NULL,
  kind             TEXT NOT NULL,
  task             TEXT NOT NULL,
  model            TEXT NOT NULL,
  request          TEXT NOT NULL DEFAULT '',
  expect           TEXT NOT NULL DEFAULT '',
  local_only       INTEGER NOT NULL DEFAULT 0,
  queue_timeout_ms INTEGER NOT NULL DEFAULT 0,
  status           TEXT NOT NULL,
  result           TEXT NOT NULL DEFAULT '',
  error_code       TEXT NOT NULL DEFAULT '',
  error            TEXT NOT NULL DEFAULT '',
  served_model     TEXT NOT NULL DEFAULT '',
  served_by        TEXT NOT NULL DEFAULT '',
  created_at       INTEGER NOT NULL,
  started_at       INTEGER NOT NULL DEFAULT 0,
  finished_at      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX jobs_status ON jobs(status, created_at);
CREATE INDEX jobs_owner ON jobs(api_key_id, created_at);
CREATE INDEX jobs_created ON jobs(created_at);
CREATE TABLE job_attempts (
  id            TEXT PRIMARY KEY,
  job_id        TEXT NOT NULL REFERENCES jobs(id),
  worker_id     TEXT NOT NULL DEFAULT '',
  provider      TEXT NOT NULL DEFAULT '',
  model         TEXT NOT NULL,
  status        TEXT NOT NULL,
  error_code    TEXT NOT NULL DEFAULT '',
  error         TEXT NOT NULL DEFAULT '',
  counted       INTEGER NOT NULL DEFAULT 1,
  started_at    INTEGER NOT NULL,
  finished_at   INTEGER NOT NULL DEFAULT 0,
  total_ms      INTEGER NOT NULL DEFAULT 0,
  ttft_ms       INTEGER NOT NULL DEFAULT 0,
  prompt_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  peak_ram      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX attempts_job ON job_attempts(job_id, started_at);
CREATE INDEX attempts_worker ON job_attempts(worker_id, started_at);
CREATE TABLE task_policies (
  task          TEXT NOT NULL,
  model         TEXT NOT NULL,
  pass_rate     REAL NOT NULL,
  min_pass_rate REAL NOT NULL,
  cloud_only    INTEGER NOT NULL,
  PRIMARY KEY (task, model)
);
CREATE TABLE cloud_usage (
  day      TEXT NOT NULL,
  provider TEXT NOT NULL,
  requests INTEGER NOT NULL DEFAULT 0,
  tokens   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, provider)
);
`}
