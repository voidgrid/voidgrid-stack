-- Signed-in browsers. Only a hash of the cookie's value is kept.
CREATE TABLE sessions (
    token_hash TEXT PRIMARY KEY,
    identity   TEXT NOT NULL,
    via        TEXT NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;

-- One-time codes. Only their hashes are kept.
CREATE TABLE recovery_codes (
    hash    TEXT PRIMARY KEY,
    used_at INTEGER
) STRICT;

CREATE TABLE api_tokens (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    name         TEXT NOT NULL UNIQUE,
    token_hash   TEXT NOT NULL UNIQUE,
    scopes       TEXT NOT NULL,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER
) STRICT;

CREATE TABLE audit (
    id     INTEGER PRIMARY KEY AUTOINCREMENT,
    at     INTEGER NOT NULL,
    actor  TEXT NOT NULL,
    action TEXT NOT NULL,
    detail TEXT NOT NULL,
    source TEXT NOT NULL
) STRICT;
