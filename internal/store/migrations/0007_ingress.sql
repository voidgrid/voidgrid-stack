-- A stack marked as ingress goes last, and alone, in a batch of updates.
ALTER TABLE stack_settings ADD COLUMN ingress INTEGER NOT NULL DEFAULT 0;
