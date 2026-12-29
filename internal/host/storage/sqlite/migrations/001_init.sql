CREATE TABLE categories (
    name         TEXT    PRIMARY KEY,
    options_json TEXT    NOT NULL DEFAULT '{}',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
);

CREATE TABLE tasks (
    id                INTEGER PRIMARY KEY CHECK (id > 0),
    protocol          TEXT    NOT NULL,
    state             TEXT    NOT NULL,
    finalizing_phase  TEXT    NOT NULL DEFAULT '',
    queue_order       INTEGER NOT NULL DEFAULT 0,

    name              TEXT    NOT NULL DEFAULT '',
    uris_json         TEXT    NOT NULL DEFAULT '[]',
    info_hash         TEXT,
    meta_blob         BLOB,

    temp_dir          TEXT    NOT NULL DEFAULT '',
    target_dir        TEXT    NOT NULL,
    options_json      TEXT    NOT NULL DEFAULT '{}',
    category          TEXT    REFERENCES categories(name) ON DELETE SET NULL,

    error_kind        TEXT    NOT NULL DEFAULT '',
    error_message     TEXT    NOT NULL DEFAULT '',

    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    completed_at      INTEGER
);

CREATE INDEX idx_tasks_state_order ON tasks (state, queue_order ASC, id ASC);
CREATE INDEX idx_tasks_info_hash   ON tasks (info_hash) WHERE info_hash IS NOT NULL;
CREATE INDEX idx_tasks_completed   ON tasks (completed_at DESC) WHERE state IN ('completed', 'error', 'removed');
CREATE INDEX idx_tasks_category    ON tasks (category) WHERE category IS NOT NULL;

CREATE TABLE task_progress (
    task_id          INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    total_length     INTEGER NOT NULL DEFAULT 0,
    completed_length INTEGER NOT NULL DEFAULT 0,
    uploaded_length  INTEGER NOT NULL DEFAULT 0,

    segments_blob    BLOB,
    bitfield_blob    BLOB,
    piece_length     INTEGER NOT NULL DEFAULT 0,
    num_pieces       INTEGER NOT NULL DEFAULT 0,

    etag             TEXT    NOT NULL DEFAULT '',
    last_modified    TEXT    NOT NULL DEFAULT '',
    accept_ranges    INTEGER NOT NULL DEFAULT 0,
    updated_at       INTEGER NOT NULL
);

CREATE TABLE task_files (
    task_id          INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    file_index       INTEGER NOT NULL CHECK (file_index >= 0),
    rel_path         TEXT    NOT NULL,
    length           INTEGER NOT NULL DEFAULT 0,
    completed_length INTEGER NOT NULL DEFAULT 0,
    selected         INTEGER NOT NULL DEFAULT 1,
    priority         INTEGER NOT NULL DEFAULT 0 CHECK (priority >= -1 AND priority <= 2),
    PRIMARY KEY (task_id, file_index)
);

CREATE TABLE tags (
    name       TEXT    PRIMARY KEY,
    created_at INTEGER NOT NULL
);

CREATE TABLE task_tags (
    task_id    INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    tag_name   TEXT    NOT NULL REFERENCES tags(name) ON DELETE CASCADE,
    PRIMARY KEY (task_id, tag_name)
);

CREATE INDEX idx_task_tags_tag_name ON task_tags (tag_name, task_id);

CREATE TABLE runtime_config (
    key        TEXT PRIMARY KEY,
    value_json TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE TABLE bt_anti_leech_bans (
    prefix         TEXT    PRIMARY KEY,
    source         TEXT    NOT NULL,
    reason         TEXT    NOT NULL,
    rule           TEXT    NOT NULL DEFAULT '',
    peer_id        TEXT    NOT NULL DEFAULT '',
    client_name    TEXT    NOT NULL DEFAULT '',
    info_hash      TEXT    NOT NULL DEFAULT '',
    uploaded_bytes INTEGER NOT NULL DEFAULT 0,
    banned_at      INTEGER NOT NULL,
    expires_at     INTEGER NOT NULL
);

CREATE INDEX idx_bt_anti_leech_bans_expires_at ON bt_anti_leech_bans (expires_at ASC);

CREATE TABLE rss_feeds (
    id                   TEXT    PRIMARY KEY,
    name                 TEXT    NOT NULL UNIQUE,
    url                  TEXT    NOT NULL,
    enabled              INTEGER NOT NULL DEFAULT 1,
    poll_interval_ms     INTEGER NOT NULL DEFAULT 0,
    cookie               TEXT    NOT NULL DEFAULT '',
    headers_json         TEXT    NOT NULL DEFAULT '{}',
    user_agent           TEXT    NOT NULL DEFAULT '',
    backfill             INTEGER NOT NULL DEFAULT 0,
    default_category     TEXT    NOT NULL DEFAULT '',
    default_tags_json    TEXT    NOT NULL DEFAULT '[]',
    etag                 TEXT    NOT NULL DEFAULT '',
    last_modified        TEXT    NOT NULL DEFAULT '',
    seeded               INTEGER NOT NULL DEFAULT 0,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    last_attempt_at      INTEGER NOT NULL DEFAULT 0,
    last_success_at      INTEGER NOT NULL DEFAULT 0,
    next_poll_at         INTEGER NOT NULL DEFAULT 0,
    last_error           TEXT    NOT NULL DEFAULT '',
    last_item_count      INTEGER NOT NULL DEFAULT 0,
    created_at           INTEGER NOT NULL,
    updated_at           INTEGER NOT NULL
);

CREATE TABLE rss_rules (
    id                     TEXT    PRIMARY KEY,
    name                   TEXT    NOT NULL UNIQUE,
    enabled                INTEGER NOT NULL DEFAULT 1,
    priority               INTEGER NOT NULL DEFAULT 100,
    feed_ids_json          TEXT    NOT NULL DEFAULT '[]',
    include_regex          TEXT    NOT NULL DEFAULT '',
    exclude_regex          TEXT    NOT NULL DEFAULT '',
    case_sensitive         INTEGER NOT NULL DEFAULT 0,
    match_fields_json      TEXT    NOT NULL DEFAULT '["title"]',
    min_size_bytes         INTEGER NOT NULL DEFAULT 0,
    max_size_bytes         INTEGER NOT NULL DEFAULT 0,
    episode_filter         TEXT    NOT NULL DEFAULT '',
    smart_episode          INTEGER NOT NULL DEFAULT 0,
    category               TEXT    NOT NULL DEFAULT '',
    auto_create_category   INTEGER NOT NULL DEFAULT 0,
    tags_json              TEXT    NOT NULL DEFAULT '[]',
    save_dir               TEXT    NOT NULL DEFAULT '',
    paused                 INTEGER NOT NULL DEFAULT 0,
    stop_on_match          INTEGER NOT NULL DEFAULT 1,
    max_downloads_per_poll INTEGER NOT NULL DEFAULT 0,
    matched_count          INTEGER NOT NULL DEFAULT 0,
    last_matched_at        INTEGER NOT NULL DEFAULT 0,
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL
);

CREATE INDEX idx_rss_rules_priority ON rss_rules (priority ASC, id ASC);

CREATE TABLE rss_seen_items (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    feed_id               TEXT    NOT NULL REFERENCES rss_feeds(id) ON DELETE CASCADE,
    item_key              TEXT    NOT NULL,
    guid                  TEXT    NOT NULL DEFAULT '',
    link_hash             TEXT    NOT NULL DEFAULT '',
    info_hash             TEXT    NOT NULL DEFAULT '',
    episode_key           TEXT    NOT NULL DEFAULT '',
    title                 TEXT    NOT NULL DEFAULT '',
    download_url_redacted TEXT    NOT NULL DEFAULT '',
    size_bytes            INTEGER NOT NULL DEFAULT 0,
    published_at          INTEGER NOT NULL DEFAULT 0,
    status                TEXT    NOT NULL,
    rule_id               TEXT    NOT NULL DEFAULT '',
    task_id               INTEGER NOT NULL DEFAULT 0 CHECK (task_id >= 0),
    error_message         TEXT    NOT NULL DEFAULT '',
    seen_at               INTEGER NOT NULL,
    UNIQUE(feed_id, item_key)
);

CREATE INDEX idx_rss_seen_feed_time   ON rss_seen_items (feed_id, seen_at DESC);
CREATE INDEX idx_rss_seen_link_hash   ON rss_seen_items (link_hash) WHERE link_hash != '';
CREATE INDEX idx_rss_seen_info_hash   ON rss_seen_items (info_hash) WHERE info_hash != '';
CREATE INDEX idx_rss_seen_status_time ON rss_seen_items (status, seen_at DESC);

CREATE TABLE rss_rule_episodes (
    rule_id      TEXT    NOT NULL REFERENCES rss_rules(id) ON DELETE CASCADE,
    episode_key  TEXT    NOT NULL,
    title        TEXT    NOT NULL DEFAULT '',
    task_id      INTEGER NOT NULL DEFAULT 0 CHECK (task_id >= 0),
    info_hash    TEXT    NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    PRIMARY KEY (rule_id, episode_key)
);

CREATE TABLE watch_history (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    watch_id        TEXT    NOT NULL,
    rel_path        TEXT    NOT NULL,
    content_sha256  TEXT    NOT NULL,
    file_size       INTEGER NOT NULL DEFAULT 0,
    file_mtime_ms   INTEGER NOT NULL DEFAULT 0,
    kind            TEXT    NOT NULL,
    status          TEXT    NOT NULL,
    enqueued_count  INTEGER NOT NULL DEFAULT 0,
    duplicate_count INTEGER NOT NULL DEFAULT 0,
    error_count     INTEGER NOT NULL DEFAULT 0,
    task_ids_json   TEXT    NOT NULL DEFAULT '[]',
    category        TEXT    NOT NULL DEFAULT '',
    error_message   TEXT    NOT NULL DEFAULT '',
    processed_at    INTEGER NOT NULL
);

CREATE INDEX idx_watch_history_lookup ON watch_history (watch_id, rel_path, content_sha256);
CREATE INDEX idx_watch_history_time   ON watch_history (processed_at DESC);

CREATE TABLE relocate_history (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id         TEXT    NOT NULL,
    task_id         INTEGER NOT NULL DEFAULT 0 CHECK (task_id >= 0),
    task_name       TEXT    NOT NULL DEFAULT '',
    protocol        TEXT    NOT NULL DEFAULT '',
    from_dir        TEXT    NOT NULL,
    to_dir          TEXT    NOT NULL DEFAULT '',
    locator_kind    TEXT    NOT NULL DEFAULT '',
    locator_index   INTEGER NOT NULL DEFAULT -1 CHECK (locator_index >= -1),
    verify_mode     TEXT    NOT NULL DEFAULT '',
    action          TEXT    NOT NULL,
    detail          TEXT    NOT NULL DEFAULT '',
    processed_at    INTEGER NOT NULL
);

CREATE INDEX idx_relocate_history_time ON relocate_history (processed_at DESC, id DESC);
CREATE INDEX idx_relocate_history_rule ON relocate_history (rule_id, processed_at DESC, id DESC);
CREATE INDEX idx_relocate_history_task ON relocate_history (task_id, processed_at DESC, id DESC);

PRAGMA user_version = 100;
