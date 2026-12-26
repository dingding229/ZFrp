-- Additive alert-only delivery state. Depends on 0262–0265.
ALTER TABLE alert_channels ADD COLUMN success_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_channels ADD COLUMN error_sticky INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_deliveries ADD COLUMN refusal_success_count INTEGER;
ALTER TABLE alert_deliveries ADD COLUMN refusal_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_deliveries ADD COLUMN smtp_delivered TEXT;
CREATE INDEX idx_alert_deliveries_pending_created ON alert_deliveries(created_at,id) WHERE status='pending';
