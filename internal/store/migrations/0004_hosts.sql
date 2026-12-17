-- Approved agents.
CREATE TABLE hosts (
    id               TEXT PRIMARY KEY,
    name             TEXT NOT NULL UNIQUE,
    address          TEXT NOT NULL,           -- host:port the server dials
    hostname         TEXT NOT NULL,
    certificate      BLOB NOT NULL,           -- the only one accepted from the agent
    next_certificate BLOB,                    -- also accepted while a renewal is under way
    enrolled_at      INTEGER NOT NULL,
    last_seen        INTEGER NOT NULL DEFAULT 0,
    last_error       TEXT NOT NULL DEFAULT '',
    info             TEXT NOT NULL DEFAULT '' -- what the agent last reported, as JSON
) STRICT;

-- An approved registration holds what the agent still has to collect.
ALTER TABLE registrations ADD COLUMN host_id TEXT NOT NULL DEFAULT '';
ALTER TABLE registrations ADD COLUMN issued BLOB;
