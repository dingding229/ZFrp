-- Keep the last known ownership for late samples from deleted tunnels.
ALTER TABLE traffic_cursors ADD COLUMN node_id TEXT NOT NULL DEFAULT '';
ALTER TABLE traffic_cursors ADD COLUMN present INTEGER NOT NULL DEFAULT 1 CHECK (present IN (0, 1));
ALTER TABLE traffic_cursors ADD COLUMN received_at INTEGER NOT NULL DEFAULT 0;
