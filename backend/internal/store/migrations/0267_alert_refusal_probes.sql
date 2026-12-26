-- Additive alert-only changes. Depends on 0264 and 0266.
ALTER TABLE alert_deliveries ADD COLUMN force_single INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_channels ADD COLUMN last_refused_delivery TEXT;
-- Older refusal_count stored raw rejections, not confirmed rounds.
ALTER TABLE alert_deliveries ADD COLUMN refusal_rounds INTEGER NOT NULL DEFAULT 0;
