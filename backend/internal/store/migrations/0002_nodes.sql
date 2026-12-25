-- 节点（一台装了 agent 的机器）、注册码、命令与事件。

CREATE TABLE nodes (
    id                TEXT PRIMARY KEY,
    name              TEXT NOT NULL UNIQUE COLLATE NOCASE,
    role              TEXT NOT NULL CHECK (role IN ('frps', 'frpc', 'hybrid')),
    remark            TEXT NOT NULL DEFAULT '',
    hostname          TEXT NOT NULL DEFAULT '',
    os                TEXT NOT NULL DEFAULT '',
    arch              TEXT NOT NULL DEFAULT '',
    agent_version     TEXT NOT NULL DEFAULT '',
    protocol_version  INTEGER NOT NULL DEFAULT 0,
    capabilities      TEXT NOT NULL DEFAULT '[]',      -- JSON 字符串数组
    last_ip           TEXT NOT NULL DEFAULT '',
    last_seen_at      INTEGER,                         -- 在线与否由内存中的连接判断，不落库
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL
) STRICT;

CREATE TABLE node_credentials (
    id           TEXT PRIMARY KEY,
    node_id      TEXT NOT NULL REFERENCES nodes (id) ON DELETE CASCADE,
    secret_hash  BLOB NOT NULL UNIQUE,                 -- SHA-256；密钥由 agent 生成
    status       TEXT NOT NULL CHECK (status IN ('pending', 'active', 'revoked')),
    created_at   INTEGER NOT NULL,
    activated_at INTEGER,
    last_used_at INTEGER,
    revoked_at   INTEGER,
    rotation_id  TEXT,                                 -- 产生它的 credential.rotate 命令 ID；注册得到的为空
    CHECK (status <> 'pending' OR rotation_id IS NOT NULL)
) STRICT;
CREATE UNIQUE INDEX uq_node_credentials_active ON node_credentials (node_id) WHERE status = 'active';
CREATE UNIQUE INDEX uq_node_credentials_pending ON node_credentials (node_id) WHERE status = 'pending';

CREATE TABLE enrollments (
    id                 TEXT PRIMARY KEY,
    code_hash          BLOB NOT NULL UNIQUE,           -- SHA-256
    node_id            TEXT REFERENCES nodes (id) ON DELETE CASCADE,  -- 非空表示给已有节点重新接入
    node_name          TEXT NOT NULL,
    role               TEXT NOT NULL CHECK (role IN ('frps', 'frpc', 'hybrid')),
    expires_at         INTEGER NOT NULL,
    used_at            INTEGER,
    used_secret_hash   BLOB,                           -- 相同注册码+相同哈希的重试返回相同结果
    used_node_id       TEXT REFERENCES nodes (id) ON DELETE SET NULL,
    created_at         INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_enrollments_expires ON enrollments (expires_at);

CREATE TABLE node_commands (
    id            TEXT PRIMARY KEY,                    -- 即协议中的命令 ID，重发时不变
    node_id       TEXT NOT NULL REFERENCES nodes (id) ON DELETE CASCADE,
    type          TEXT NOT NULL,
    payload_enc   BLOB NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('pending', 'sent', 'succeeded', 'failed', 'expired')),
    error_code    TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    sent_at       INTEGER,
    finished_at   INTEGER,
    expires_at    INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_node_commands_open ON node_commands (node_id, created_at) WHERE status IN ('pending', 'sent');

CREATE TABLE node_events (
    id           TEXT PRIMARY KEY,                     -- agent 上报的事件沿用其 ID，重复上报自动去重
    node_id      TEXT NOT NULL REFERENCES nodes (id) ON DELETE CASCADE,
    instance_id  TEXT,                                 -- 实例删除后仍保留历史，故不设外键
    level        TEXT NOT NULL CHECK (level IN ('info', 'warning', 'error')),
    type         TEXT NOT NULL,
    message      TEXT NOT NULL,
    detail       TEXT NOT NULL DEFAULT '{}',
    occurred_at  INTEGER NOT NULL,
    created_at   INTEGER NOT NULL
) STRICT;
CREATE INDEX idx_node_events_occurred ON node_events (occurred_at DESC, id DESC);
CREATE INDEX idx_node_events_node ON node_events (node_id, occurred_at DESC);
