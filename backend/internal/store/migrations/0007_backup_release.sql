CREATE TABLE backups (
    id              TEXT PRIMARY KEY,
    file_name       TEXT NOT NULL UNIQUE,               -- 仅文件名，位于数据目录 backups/ 下
    trigger         TEXT NOT NULL CHECK (trigger IN ('manual', 'scheduled', 'pre_restore', 'pre_migration')),
    status          TEXT NOT NULL CHECK (status IN ('running', 'succeeded', 'failed')),
    size_bytes      INTEGER NOT NULL DEFAULT 0,
    sha256          TEXT NOT NULL DEFAULT '',
    app_version     TEXT NOT NULL,
    schema_version  INTEGER NOT NULL,
    error_message   TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    finished_at     INTEGER
) STRICT;
CREATE INDEX idx_backups_created ON backups (created_at DESC);

CREATE TABLE backup_schedule (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    enabled         INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    time_of_day     TEXT NOT NULL,                      -- HH:MM，面板时区
    interval_days   INTEGER NOT NULL CHECK (interval_days BETWEEN 1 AND 30),
    keep_count      INTEGER NOT NULL CHECK (keep_count BETWEEN 1 AND 365),
    passphrase_enc  BLOB,                               -- 定时备份无人值守，口令需加密保存
    last_run_at     INTEGER,
    updated_at      INTEGER NOT NULL
) STRICT;

CREATE TABLE frp_releases (
    version       TEXT PRIMARY KEY,                     -- 不带 v 前缀
    published_at  INTEGER,
    prerelease    INTEGER NOT NULL DEFAULT 0 CHECK (prerelease IN (0, 1)),
    support       TEXT NOT NULL CHECK (support IN ('baseline', 'tested', 'untested', 'blocked')),
    notes_url     TEXT NOT NULL DEFAULT '',
    fetched_at    INTEGER NOT NULL
) STRICT;

CREATE TABLE frp_release_assets (
    version    TEXT NOT NULL REFERENCES frp_releases (version) ON DELETE CASCADE,
    os         TEXT NOT NULL,
    arch       TEXT NOT NULL,
    file_name  TEXT NOT NULL,
    sha256     TEXT NOT NULL CHECK (length(sha256) = 64),   -- 取自官方 frp_sha256_checksums.txt
    PRIMARY KEY (version, os, arch)
) STRICT, WITHOUT ROWID;

CREATE TABLE upgrade_jobs (
    id              TEXT PRIMARY KEY,
    target_version  TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('pending', 'running', 'succeeded', 'partial', 'failed')),
    created_at      INTEGER NOT NULL,
    finished_at     INTEGER
) STRICT;
CREATE INDEX idx_upgrade_jobs_created ON upgrade_jobs (created_at DESC);

CREATE TABLE upgrade_job_items (
    job_id         TEXT NOT NULL REFERENCES upgrade_jobs (id) ON DELETE CASCADE,
    instance_id    TEXT NOT NULL REFERENCES instances (id) ON DELETE CASCADE,
    from_version   TEXT NOT NULL,
    status         TEXT NOT NULL CHECK (status IN
                   ('pending', 'downloading', 'verifying', 'switching', 'checking',
                    'succeeded', 'rolled_back', 'failed')),
    error_code     TEXT NOT NULL DEFAULT '',
    error_message  TEXT NOT NULL DEFAULT '',
    updated_at     INTEGER NOT NULL,
    PRIMARY KEY (job_id, instance_id)
) STRICT, WITHOUT ROWID;
-- 同一实例同时只能有一个进行中的升级。
CREATE UNIQUE INDEX uq_upgrade_items_active ON upgrade_job_items (instance_id)
    WHERE status IN ('pending', 'downloading', 'verifying', 'switching', 'checking');
