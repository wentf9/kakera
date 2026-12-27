CREATE TABLE categories (
    name         TEXT    PRIMARY KEY,
    options_json TEXT    NOT NULL DEFAULT '{}',
    created_at   INTEGER NOT NULL,
    updated_at   INTEGER NOT NULL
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

ALTER TABLE tasks ADD COLUMN category TEXT REFERENCES categories(name) ON DELETE SET NULL;

CREATE INDEX idx_tasks_category ON tasks (category) WHERE category IS NOT NULL;
