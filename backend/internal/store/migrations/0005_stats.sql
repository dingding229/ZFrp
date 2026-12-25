-- 流量统计。frps 的计数在内存中、按天归零，面板按差值累加。

-- 样本按 agent 分配的序号去重，不依赖设备时钟。与游标、汇总在同一事务更新，提交后才回复 ack。
-- 已退役的流保留记录，不能再成为当前流。
CREATE TABLE traffic_streams (
    frps_id        TEXT NOT NULL REFERENCES frps_servers (id) ON DELETE CASCADE,
    stream_id      TEXT NOT NULL,                       -- agent 本地状态重建后变化，序号重新开始
    last_sequence  INTEGER NOT NULL,
    retired_at     INTEGER,                             -- 空表示当前流
    updated_at     INTEGER NOT NULL,
    PRIMARY KEY (frps_id, stream_id)
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX uq_traffic_streams_current ON traffic_streams (frps_id) WHERE retired_at IS NULL;

CREATE TABLE traffic_cursors (
    frps_id      TEXT NOT NULL REFERENCES frps_servers (id) ON DELETE CASCADE,
    proxy_name   TEXT NOT NULL,
    epoch        TEXT NOT NULL,                         -- frps 进程启动标识，重启即变化
    server_day   TEXT NOT NULL,                         -- frps 本地日期 YYYY-MM-DD
    last_in      INTEGER NOT NULL,
    last_out     INTEGER NOT NULL,
    sampled_at   INTEGER NOT NULL,                      -- 仅供参考，不参与去重
    PRIMARY KEY (frps_id, proxy_name)
) STRICT, WITHOUT ROWID;

-- 不对隧道设外键：隧道删除后历史总量仍需保留。
CREATE TABLE traffic_hourly (
    bucket_at    INTEGER NOT NULL,                      -- UTC 整点毫秒
    frps_id      TEXT NOT NULL,
    node_id      TEXT NOT NULL,
    tunnel_id    TEXT NOT NULL,
    bytes_in     INTEGER NOT NULL DEFAULT 0,
    bytes_out    INTEGER NOT NULL DEFAULT 0,
    max_conns    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (bucket_at, frps_id, tunnel_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_traffic_hourly_tunnel ON traffic_hourly (tunnel_id, bucket_at);
CREATE INDEX idx_traffic_hourly_node ON traffic_hourly (node_id, bucket_at);

CREATE TABLE traffic_daily (
    day          TEXT NOT NULL,                         -- 按面板时区的 YYYY-MM-DD
    frps_id      TEXT NOT NULL,
    node_id      TEXT NOT NULL,
    tunnel_id    TEXT NOT NULL,
    bytes_in     INTEGER NOT NULL DEFAULT 0,
    bytes_out    INTEGER NOT NULL DEFAULT 0,
    max_conns    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (day, frps_id, tunnel_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_traffic_daily_tunnel ON traffic_daily (tunnel_id, day);
CREATE INDEX idx_traffic_daily_node ON traffic_daily (node_id, day);
