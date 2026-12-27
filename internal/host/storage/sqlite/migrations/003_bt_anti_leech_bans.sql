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
