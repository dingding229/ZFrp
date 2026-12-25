CREATE TABLE frp_release_refresh (
    id            INTEGER PRIMARY KEY CHECK (id = 1),
    etag          TEXT NOT NULL DEFAULT '',
    last_modified TEXT NOT NULL DEFAULT '',
    succeeded_at  INTEGER,
    status        TEXT NOT NULL DEFAULT 'empty' CHECK (status IN ('empty', 'fresh', 'rate_limited', 'unavailable', 'invalid_response')),
    retry_at      INTEGER NOT NULL DEFAULT 0
) STRICT;

-- 0007 的升级任务子项会随实例删除，用于保持其既有约束。运行记录不级联删除，
-- 以便节点/实例下线后仍能查到结果，或对账已落库但尚未处理的结果。
CREATE TABLE upgrade_item_runs (
    job_id        TEXT NOT NULL REFERENCES upgrade_jobs (id) ON DELETE CASCADE,
    instance_id   TEXT NOT NULL,
    node_id       TEXT NOT NULL,
    instance_name TEXT NOT NULL,
    node_name     TEXT NOT NULL,
    from_version  TEXT NOT NULL,
    status        TEXT NOT NULL CHECK (status IN ('pending', 'downloading', 'verifying', 'switching',
                                                 'checking', 'succeeded', 'failed', 'rolled_back')),
    error_code    TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    updated_at    INTEGER NOT NULL,
    command_id    TEXT UNIQUE,
    -- 命令在对账前不得被清理。终态写入时清除这一引用，但保留 command_id。
    open_command_id TEXT REFERENCES node_commands (id) ON DELETE RESTRICT,
    CHECK (open_command_id IS NULL OR open_command_id = command_id),
    PRIMARY KEY (job_id, instance_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_upgrade_runs_active_node ON upgrade_item_runs (node_id)
    WHERE status IN ('pending', 'downloading', 'verifying', 'switching', 'checking');
