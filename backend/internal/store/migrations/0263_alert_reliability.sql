-- Depends on 0262_alert_runtime.sql. All tables belong to alert.
DROP TABLE alert_signals;
ALTER TABLE alert_rules ADD COLUMN enabled_at INTEGER NOT NULL DEFAULT 0;
UPDATE alert_rules SET enabled_at=created_at;
ALTER TABLE alert_conditions ADD COLUMN healthy_since INTEGER;
ALTER TABLE alert_conditions ADD COLUMN confirmed INTEGER NOT NULL DEFAULT 1;
ALTER TABLE alert_channels ADD COLUMN pause_until INTEGER;
ALTER TABLE alert_channels ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
ALTER TABLE alert_channels ADD COLUMN config_blocked INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_events ADD COLUMN rule_name TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_alert_events_resolved ON alert_events (resolved_at,id) WHERE status='resolved';
ALTER TABLE alert_deliveries ADD COLUMN batch_id TEXT;
CREATE INDEX idx_alert_deliveries_batch ON alert_deliveries(batch_id) WHERE batch_id IS NOT NULL;
ALTER TABLE alert_channels ADD COLUMN pause_started_at INTEGER;
