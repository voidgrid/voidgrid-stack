-- What was done to stacks, with the output the agent printed. Never stack
-- definitions or .env contents.
CREATE TABLE jobs (
    id          TEXT PRIMARY KEY,
    host_id     TEXT NOT NULL,
    host_name   TEXT NOT NULL,
    project     TEXT NOT NULL,
    dir         TEXT NOT NULL,
    service     TEXT NOT NULL DEFAULT '',
    action      TEXT NOT NULL,
    actor       TEXT NOT NULL,
    agent_job   TEXT NOT NULL,
    status      TEXT NOT NULL,           -- running, succeeded, failed or lost
    exit_code   INTEGER NOT NULL DEFAULT 0,
    error       TEXT NOT NULL DEFAULT '',
    started_at  INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0,
    output      BLOB NOT NULL DEFAULT x''
) STRICT;
CREATE INDEX jobs_started ON jobs (started_at);

-- Choices made on the server about a stack the agent finds.
CREATE TABLE stack_settings (
    host_id  TEXT NOT NULL,
    dir      TEXT NOT NULL,
    project  TEXT NOT NULL,
    profiles TEXT NOT NULL, -- comma-separated
    PRIMARY KEY (host_id, dir, project)
) STRICT;
