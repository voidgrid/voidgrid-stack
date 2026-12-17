-- Agents that presented a valid join token and wait for a decision.
CREATE TABLE registrations (
    id          TEXT PRIMARY KEY,
    fingerprint TEXT NOT NULL UNIQUE, -- of the agent's self-signed certificate
    certificate BLOB NOT NULL,
    hostname    TEXT NOT NULL,
    address     TEXT NOT NULL,
    version     TEXT NOT NULL,
    status      TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    last_seen   INTEGER NOT NULL
) STRICT;
