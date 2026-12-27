CREATE TABLE tasks (
    id                INTEGER PRIMARY KEY,
    gid               TEXT    NOT NULL UNIQUE,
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

    error_code        INTEGER NOT NULL DEFAULT 0,
    error_message     TEXT    NOT NULL DEFAULT '',

    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    completed_at      INTEGER
);

CREATE INDEX idx_tasks_state_order ON tasks (state, queue_order ASC, id ASC);
CREATE INDEX idx_tasks_info_hash   ON tasks (info_hash) WHERE info_hash IS NOT NULL;
CREATE INDEX idx_tasks_completed   ON tasks (completed_at DESC) WHERE state IN ('completed', 'error', 'removed');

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
    file_index       INTEGER NOT NULL,
    rel_path         TEXT    NOT NULL,
    length           INTEGER NOT NULL DEFAULT 0,
    completed_length INTEGER NOT NULL DEFAULT 0,
    selected         INTEGER NOT NULL DEFAULT 1,
    priority         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (task_id, file_index)
);

CREATE TABLE global_options (
    key        TEXT PRIMARY KEY,
    value_json TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
);
