-- Only explicitly managed scheduled backups may be removed by retention.
-- Imported and pre-existing records default to administrator-only deletion.
CREATE TABLE backup_retention_managed (
    backup_id TEXT PRIMARY KEY REFERENCES backups (id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Operation results are separate from inventory reconciliation. The last
-- result survives archive deletion and is not replaced by rediscovery.
CREATE TABLE backup_last_outcome (
    slot        INTEGER PRIMARY KEY CHECK (slot = 1),
    backup_id   TEXT NOT NULL,
    status      TEXT NOT NULL CHECK (status IN ('succeeded', 'failed')),
    finished_at INTEGER NOT NULL,
    sequence    INTEGER NOT NULL CHECK (sequence > 0)
) STRICT;
