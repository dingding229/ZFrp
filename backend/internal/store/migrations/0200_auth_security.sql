-- 待确认的两步验证密钥与正式密钥分别加密。待确认密钥绑定发起会话并自动过期。
ALTER TABLE admin ADD COLUMN totp_pending_enc BLOB;
ALTER TABLE admin ADD COLUMN totp_pending_session_id TEXT;
ALTER TABLE admin ADD COLUMN totp_pending_until INTEGER;
CREATE INDEX idx_login_attempts_created ON login_attempts (created_at);
ALTER TABLE login_attempts ADD COLUMN reserved_until INTEGER;
ALTER TABLE audit_logs ADD COLUMN source_key TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_audit_logs_failed_source ON audit_logs (source_key, created_at) WHERE result = 'failure';
CREATE TABLE auth_totp_backoff (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    failures INTEGER NOT NULL,
    last_failure_at INTEGER NOT NULL,
    retry_at INTEGER NOT NULL
) STRICT;
