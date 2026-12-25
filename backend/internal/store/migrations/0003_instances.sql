-- 实例：节点上由 agent 管理的一个 frps 或 frpc 进程。frps/frpc 表是它的一对一扩展。

CREATE TABLE instances (
    id                   TEXT PRIMARY KEY,
    node_id              TEXT NOT NULL REFERENCES nodes (id) ON DELETE RESTRICT,
    kind                 TEXT NOT NULL CHECK (kind IN ('frps', 'frpc')),
    name                 TEXT NOT NULL,
    desired_state        TEXT NOT NULL DEFAULT 'running' CHECK (desired_state IN ('running', 'stopped')),
    desired_version      TEXT NOT NULL,                 -- 期望 frp 版本，不带 v 前缀
    actual_state         TEXT NOT NULL DEFAULT 'unknown'
                         CHECK (actual_state IN ('unknown', 'starting', 'running', 'stopped', 'failed')),
    actual_version       TEXT NOT NULL DEFAULT '',
    latest_revision      INTEGER NOT NULL DEFAULT 0,    -- 已分配的最大修订号
    applied_revision     INTEGER NOT NULL DEFAULT 0,    -- agent 确认正在使用的修订号
    latest_seq           INTEGER NOT NULL DEFAULT 0,    -- 已分配的最大命令序号
    last_error           TEXT NOT NULL DEFAULT '',
    status_at            INTEGER,
    deleting_at          INTEGER,                       -- 非空：等待 agent 确认移除
    created_at           INTEGER NOT NULL,
    updated_at           INTEGER NOT NULL,
    UNIQUE (node_id, kind, name),
    UNIQUE (id, kind),
    UNIQUE (id, kind, node_id)                          -- 供 frpc_clients 引用，保证两处节点一致
) STRICT;

-- agent 上报、但面板没有记录的实例，通常出现在恢复旧备份之后。只隔离，由管理员确认后才移除。
CREATE TABLE orphan_instances (
    node_id       TEXT NOT NULL REFERENCES nodes (id) ON DELETE CASCADE,
    instance_id   TEXT NOT NULL,
    kind          TEXT NOT NULL CHECK (kind IN ('frps', 'frpc')),
    report        TEXT NOT NULL,                        -- 最近一次 InstanceReport，JSON
    removing_at   INTEGER,                              -- 非空：管理员已确认，等待 agent 移除
    first_seen_at INTEGER NOT NULL,
    last_seen_at  INTEGER NOT NULL,
    PRIMARY KEY (node_id, instance_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE config_revisions (
    instance_id    TEXT NOT NULL REFERENCES instances (id) ON DELETE CASCADE,
    revision       INTEGER NOT NULL CHECK (revision > 0),
    content_enc    BLOB NOT NULL,                       -- 完整下发内容，含敏感值
    content_sha256 TEXT NOT NULL,
    frp_version    TEXT NOT NULL,
    reason         TEXT NOT NULL,                       -- 形如 "tunnel.update"
    status         TEXT NOT NULL
                   CHECK (status IN ('pending', 'applying', 'applied', 'rolled_back', 'failed', 'superseded')),
    error_code     TEXT NOT NULL DEFAULT '',
    error_message  TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    finished_at    INTEGER,
    PRIMARY KEY (instance_id, revision)
) STRICT, WITHOUT ROWID;

CREATE TABLE frps_servers (
    id                  TEXT PRIMARY KEY,
    kind                TEXT NOT NULL DEFAULT 'frps' CHECK (kind = 'frps'),
    public_host         TEXT NOT NULL,                  -- frpc 连接用的域名或 IP
    bind_addr           TEXT NOT NULL DEFAULT '0.0.0.0',
    bind_port           INTEGER NOT NULL CHECK (bind_port BETWEEN 1 AND 65535),
    kcp_bind_port       INTEGER CHECK (kcp_bind_port BETWEEN 1 AND 65535),
    quic_bind_port      INTEGER CHECK (quic_bind_port BETWEEN 1 AND 65535),
    vhost_http_port     INTEGER CHECK (vhost_http_port BETWEEN 1 AND 65535),
    vhost_https_port    INTEGER CHECK (vhost_https_port BETWEEN 1 AND 65535),
    tcpmux_connect_port INTEGER CHECK (tcpmux_connect_port BETWEEN 1 AND 65535),
    subdomain_host      TEXT NOT NULL DEFAULT '',
    auth_token_enc      BLOB NOT NULL,
    options             TEXT NOT NULL DEFAULT '{}',     -- 其余 frps 选项，结构见 openapi FrpsOptions
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL,
    FOREIGN KEY (id, kind) REFERENCES instances (id, kind) ON DELETE CASCADE
) STRICT;

CREATE TABLE frps_allow_ports (
    frps_id     TEXT NOT NULL REFERENCES frps_servers (id) ON DELETE CASCADE,
    port_start  INTEGER NOT NULL CHECK (port_start BETWEEN 1 AND 65535),
    port_end    INTEGER NOT NULL CHECK (port_end BETWEEN 1 AND 65535),
    PRIMARY KEY (frps_id, port_start),
    CHECK (port_end >= port_start)
) STRICT, WITHOUT ROWID;

-- 同一设备连接多台 frps 时，每台 frps 对应一个独立的 frpc 实例。
CREATE TABLE frpc_clients (
    id                 TEXT PRIMARY KEY,
    kind               TEXT NOT NULL DEFAULT 'frpc' CHECK (kind = 'frpc'),
    node_id            TEXT NOT NULL,                   -- 必须与 instances.node_id 相同
    frps_id            TEXT NOT NULL REFERENCES frps_servers (id) ON DELETE RESTRICT,
    transport_protocol TEXT NOT NULL DEFAULT 'tcp'
                       CHECK (transport_protocol IN ('tcp', 'kcp', 'quic', 'websocket', 'wss')),
    options            TEXT NOT NULL DEFAULT '{}',      -- 其余 frpc 公共选项，结构见 openapi FrpcOptions
    created_at         INTEGER NOT NULL,
    updated_at         INTEGER NOT NULL,
    UNIQUE (node_id, frps_id),
    UNIQUE (id, frps_id),
    FOREIGN KEY (id, kind, node_id) REFERENCES instances (id, kind, node_id) ON DELETE CASCADE
) STRICT;
CREATE INDEX idx_frpc_clients_frps ON frpc_clients (frps_id);
