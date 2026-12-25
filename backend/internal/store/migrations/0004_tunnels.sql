-- 隧道与访问端。frp 中的代理名固定使用 tunnels.id，因此改显示名不会断线，也不影响统计。

CREATE TABLE tunnels (
    id              TEXT PRIMARY KEY,
    frpc_id         TEXT NOT NULL,
    frps_id         TEXT NOT NULL,                      -- 冗余自 frpc_clients，用于按 frps 做唯一约束
    name            TEXT NOT NULL,
    type            TEXT NOT NULL
                    CHECK (type IN ('tcp', 'udp', 'http', 'https', 'tcpmux', 'stcp', 'sudp', 'xtcp')),
    enabled         INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    local_ip        TEXT NOT NULL DEFAULT '127.0.0.1',
    local_port      INTEGER CHECK (local_port BETWEEN 1 AND 65535),   -- 使用 plugin 时为空
    remote_port     INTEGER CHECK (remote_port BETWEEN 1 AND 65535),
    subdomain       TEXT COLLATE NOCASE,
    lb_group        TEXT NOT NULL DEFAULT '',
    secrets_enc     BLOB,                               -- secretKey、httpPassword、groupKey、插件口令、所有请求头与响应头
    options         TEXT NOT NULL DEFAULT '{}',         -- 其余选项，结构见 openapi TunnelOptions
    remark          TEXT NOT NULL DEFAULT '',
    runtime_status  TEXT NOT NULL DEFAULT 'unknown'
                    CHECK (runtime_status IN ('unknown', 'waiting', 'running', 'error', 'offline')),
    runtime_error   TEXT NOT NULL DEFAULT '',
    runtime_at      INTEGER,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (frpc_id, name),
    UNIQUE (id, frps_id),
    FOREIGN KEY (frpc_id, frps_id) REFERENCES frpc_clients (id, frps_id) ON DELETE RESTRICT,
    CHECK ((type IN ('tcp', 'udp')) = (remote_port IS NOT NULL)),
    CHECK (subdomain IS NULL OR type IN ('http', 'https', 'tcpmux'))
) STRICT;
CREATE INDEX idx_tunnels_frps ON tunnels (frps_id);
-- 停用的隧道仍占用端口，避免重新启用时才发现冲突；负载均衡组允许共用端口，由业务层检查。
CREATE UNIQUE INDEX uq_tunnels_remote_port ON tunnels (frps_id, type, remote_port)
    WHERE remote_port IS NOT NULL AND lb_group = '';

CREATE TABLE tunnel_domains (
    tunnel_id  TEXT NOT NULL REFERENCES tunnels (id) ON DELETE CASCADE,
    domain     TEXT NOT NULL COLLATE NOCASE,
    PRIMARY KEY (tunnel_id, domain)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_tunnel_domains_domain ON tunnel_domains (domain);

CREATE TABLE visitors (
    id                TEXT PRIMARY KEY,
    frpc_id           TEXT NOT NULL,
    frps_id           TEXT NOT NULL,
    target_tunnel_id  TEXT NOT NULL,                    -- 复合外键保证访问端与目标隧道在同一台 frps
    name              TEXT NOT NULL,
    enabled           INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    bind_addr         TEXT NOT NULL DEFAULT '127.0.0.1',
    bind_port         INTEGER NOT NULL CHECK (bind_port BETWEEN 1 AND 65535),
    options           TEXT NOT NULL DEFAULT '{}',
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    UNIQUE (frpc_id, name),
    FOREIGN KEY (frpc_id, frps_id) REFERENCES frpc_clients (id, frps_id) ON DELETE RESTRICT,
    FOREIGN KEY (target_tunnel_id, frps_id) REFERENCES tunnels (id, frps_id) ON DELETE CASCADE
) STRICT;
CREATE INDEX idx_visitors_target ON visitors (target_tunnel_id);
