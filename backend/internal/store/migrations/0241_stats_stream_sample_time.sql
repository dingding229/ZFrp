-- Diagnostic watermark only. Ordering and deduplication still use sequence.
ALTER TABLE traffic_streams ADD COLUMN last_sampled_at INTEGER;
