-- Diagnostic watermark only. Ordering and deduplication still use sequence.
ALTER TABLE traffic_streams ADD COLUMN last_sampled_at INTEGER;

-- Retention can walk old absent cursors in bounded batches without scanning active ones.
CREATE INDEX idx_traffic_cursors_absent_received ON traffic_cursors (received_at) WHERE present=0;
