CREATE TABLE alert_channels (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE COLLATE NOCASE,
    type        TEXT NOT NULL CHECK (type IN ('telegram', 'email', 'webhook')),
    enabled     INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    config_enc  BLOB NOT NULL,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE alert_rules (
    id                TEXT PRIMARY KEY,
    name              TEXT NOT NULL,
    type              TEXT NOT NULL CHECK (type IN
                      ('node_offline', 'instance_down', 'tunnel_error', 'deploy_failed',
                       'upgrade_failed', 'traffic_threshold', 'login_failed', 'backup_failed')),
    enabled           INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    params            TEXT NOT NULL DEFAULT '{}',
    for_seconds       INTEGER NOT NULL DEFAULT 0 CHECK (for_seconds >= 0),
    cooldown_seconds  INTEGER NOT NULL DEFAULT 3600 CHECK (cooldown_seconds >= 0),
    notify_recovery   INTEGER NOT NULL DEFAULT 1 CHECK (notify_recovery IN (0, 1)),
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL
) STRICT;

CREATE TABLE alert_rule_channels (
    rule_id     TEXT NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
    channel_id  TEXT NOT NULL REFERENCES alert_channels (id) ON DELETE CASCADE,
    PRIMARY KEY (rule_id, channel_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE alert_events (
    id           TEXT PRIMARY KEY,
    rule_id      TEXT REFERENCES alert_rules (id) ON DELETE SET NULL,
    rule_type    TEXT NOT NULL,
    target_type  TEXT NOT NULL,
    target_id    TEXT NOT NULL,
    status       TEXT NOT NULL CHECK (status IN ('firing', 'resolved')),
    message      TEXT NOT NULL,
    fired_at     INTEGER NOT NULL,
    resolved_at  INTEGER
) STRICT;
CREATE INDEX idx_alert_events_fired ON alert_events (fired_at DESC, id DESC);
-- 同一规则、同一对象同时最多一条未恢复告警。
CREATE UNIQUE INDEX uq_alert_events_firing ON alert_events (rule_id, target_type, target_id)
    WHERE status = 'firing';

CREATE TABLE alert_deliveries (
    id              TEXT PRIMARY KEY,
    event_id        TEXT NOT NULL REFERENCES alert_events (id) ON DELETE CASCADE,
    channel_id      TEXT REFERENCES alert_channels (id) ON DELETE SET NULL,
    kind            TEXT NOT NULL CHECK (kind IN ('firing', 'resolved')),
    status          TEXT NOT NULL CHECK (status IN ('pending', 'sent', 'failed')),
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER,
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    sent_at         INTEGER,
    UNIQUE (event_id, channel_id, kind)
) STRICT;
CREATE INDEX idx_alert_deliveries_due ON alert_deliveries (next_attempt_at) WHERE status = 'pending';
