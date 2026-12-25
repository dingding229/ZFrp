-- 待确认的两步验证密钥与正式密钥分别加密。待确认密钥绑定发起会话并自动过期。
ALTER TABLE admin ADD COLUMN totp_pending_enc BLOB;
ALTER TABLE admin ADD COLUMN totp_pending_session_id TEXT;
ALTER TABLE admin ADD COLUMN totp_pending_until INTEGER;
CREATE INDEX idx_login_attempts_created ON login_attempts (created_at);
CREATE INDEX idx_audit_logs_login_failure_ip ON audit_logs (ip, created_at)
    WHERE action = 'auth.login' AND result = 'failure';
