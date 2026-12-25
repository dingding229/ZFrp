-- Depends on 0006_alerts.sql.
CREATE TABLE alert_conditions (
    rule_id TEXT NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
    target_type TEXT NOT NULL,
    target_id TEXT NOT NULL,
    since_at INTEGER NOT NULL,
    PRIMARY KEY (rule_id, target_type, target_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE alert_signals (
    rule_type TEXT NOT NULL,
    target_id TEXT NOT NULL,
    bad INTEGER NOT NULL CHECK (bad IN (0, 1)),
    changed_at INTEGER NOT NULL,
    observed_at INTEGER NOT NULL,
    PRIMARY KEY (rule_type, target_id)
) STRICT, WITHOUT ROWID;

-- One row per millisecond, not one row per failed request.
CREATE TABLE alert_login_buckets (
    at_ms INTEGER PRIMARY KEY,
    failures INTEGER NOT NULL CHECK (failures > 0)
) STRICT;

ALTER TABLE alert_events ADD COLUMN target_name TEXT NOT NULL DEFAULT '';
ALTER TABLE alert_deliveries ADD COLUMN channel_name TEXT NOT NULL DEFAULT '';
ALTER TABLE alert_deliveries ADD COLUMN lease_until INTEGER;
ALTER TABLE alert_deliveries ADD COLUMN lease_id TEXT;
CREATE INDEX idx_alert_events_target ON alert_events (rule_id, target_type, target_id, fired_at DESC);
CREATE INDEX idx_alert_deliveries_channel ON alert_deliveries (channel_id, status, next_attempt_at);
