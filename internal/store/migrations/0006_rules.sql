-- The standards stacks are checked against. They are data: CEL expressions the
-- agents evaluate. Never stack contents.
CREATE TABLE rules (
    id       TEXT PRIMARY KEY,
    title    TEXT NOT NULL,
    scope    TEXT NOT NULL,
    "check"  TEXT NOT NULL,
    message  TEXT NOT NULL,
    enabled  INTEGER NOT NULL,
    builtin  INTEGER NOT NULL,
    position INTEGER NOT NULL
) STRICT;

-- Places where a rule is broken on purpose. A waiver names a stack, and
-- optionally one service of it; an empty service covers the whole stack.
CREATE TABLE waivers (
    id         TEXT PRIMARY KEY,
    host_id    TEXT NOT NULL,
    dir        TEXT NOT NULL,
    project    TEXT NOT NULL,
    rule_id    TEXT NOT NULL,
    service    TEXT NOT NULL DEFAULT '',
    reason     TEXT NOT NULL,
    actor      TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL DEFAULT 0, -- 0 for never
    UNIQUE (host_id, dir, project, rule_id, service)
) STRICT;
