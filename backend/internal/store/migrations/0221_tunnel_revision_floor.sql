-- A proxy result at or below this revision may still describe its previous config.
ALTER TABLE tunnels ADD COLUMN runtime_revision_floor INTEGER NOT NULL DEFAULT 0 CHECK (runtime_revision_floor >= 0);
