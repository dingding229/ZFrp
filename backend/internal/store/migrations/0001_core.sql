-- 基础：设置、管理员、会话、审计。时间一律为 UTC 毫秒整数；*_enc 为 AES-256-GCM 密文。

CREATE TABLE settings (
    key         TEXT PRIMARY KEY,              -- 形如 "general.public_url"
    value       TEXT NOT NULL,                 -- JSON
    updated_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE admin (
    id                 INTEGER PRIMARY KEY CHECK (id = 1),   -- 单管理员
    username           TEXT NOT NULL,
    password_hash      TEXT NOT NULL,                         -- argon2id，PHC 格式
    totp_secret_enc    BLOB,
    totp_enabled       INTEGER NOT NULL DEFAULT 0 CHECK (totp_enabled IN (0, 1)),
    totp_last_step     INTEGER NOT NULL DEFAULT 0,            -- 防止同一验证码重放
    password_changed_at INTEGER NOT NULL,
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL
) STRICT;

CREATE TABLE admin_recovery_codes (
    code_hash   BLOB PRIMARY KEY,              -- SHA-256
    used_at     INTEGER
) STRICT, WITHOUT ROWID;

CREATE TABLE sessions (
    id            TEXT PRIMARY KEY,
    token_hash    BLOB NOT NULL UNIQUE,        -- SHA-256，不存原始令牌
    ip            TEXT NOT NULL DEFAULT '',
    user_agent    TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    last_seen_at  INTEGER NOT NULL,
    expires_at    INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_sessions_expires ON sessions (expires_at);

CREATE TABLE login_attempts (
    id          INTEGER PRIMARY KEY,
    ip          TEXT NOT NULL,
    success     INTEGER NOT NULL CHECK (success IN (0, 1)),
    created_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_login_attempts_ip ON login_attempts (ip, created_at);

CREATE TABLE audit_logs (
    id           TEXT PRIMARY KEY,
    actor        TEXT NOT NULL CHECK (actor IN ('admin', 'system', 'agent')),
    action       TEXT NOT NULL,                -- 形如 "tunnel.create"
    target_type  TEXT NOT NULL DEFAULT '',
    target_id    TEXT NOT NULL DEFAULT '',
    ip           TEXT NOT NULL DEFAULT '',
    request_id   TEXT NOT NULL DEFAULT '',
    result       TEXT NOT NULL CHECK (result IN ('success', 'failure')),
    detail       TEXT NOT NULL DEFAULT '{}',   -- 已脱敏 JSON
    created_at   INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_audit_logs_created ON audit_logs (created_at DESC, id DESC);
CREATE INDEX idx_audit_logs_target ON audit_logs (target_type, target_id, created_at DESC);
