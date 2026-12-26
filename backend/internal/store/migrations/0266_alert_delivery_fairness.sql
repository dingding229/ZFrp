-- Additive alert-only delivery state. Depends on 0262–0265.
ALTER TABLE alert_channels ADD COLUMN error_sticky INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_channels ADD COLUMN fresh_until INTEGER;
ALTER TABLE alert_channels ADD COLUMN split_until INTEGER;
ALTER TABLE alert_deliveries ADD COLUMN smtp_delivered TEXT;
ALTER TABLE alert_deliveries ADD COLUMN force_single INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_alert_deliveries_pending_created ON alert_deliveries(created_at,id) WHERE status='pending';
