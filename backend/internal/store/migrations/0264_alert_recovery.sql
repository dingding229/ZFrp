-- Additive alert-only changes. Depends on 0262 and 0263.
ALTER TABLE alert_channels ADD COLUMN probe_until INTEGER;
ALTER TABLE alert_channels ADD COLUMN probe_started_at INTEGER;
ALTER TABLE alert_deliveries ADD COLUMN is_digest INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_deliveries ADD COLUMN smtp_remaining TEXT;
ALTER TABLE alert_deliveries ADD COLUMN smtp_revision INTEGER;
ALTER TABLE alert_rules ADD COLUMN outcome_watermark INTEGER;
ALTER TABLE alert_channels ADD COLUMN config_revision INTEGER NOT NULL DEFAULT 0;
