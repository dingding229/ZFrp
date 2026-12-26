-- Additive alert-only changes. Depends on 0263 and 0264.
ALTER TABLE alert_channels ADD COLUMN last_error_at INTEGER;
ALTER TABLE alert_rules ADD COLUMN outcome_baseline TEXT;
