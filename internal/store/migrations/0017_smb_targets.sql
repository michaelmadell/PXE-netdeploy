-- netdeploy: foreign_keys=off
-- SMB targets, per-image sync state (ADR 0037), and the smb.sync job kind.

-- jobs: add 'smb.sync' to the kind CHECK (SQLite's 12-step rebuild).
CREATE TABLE jobs_new (
    id               TEXT    PRIMARY KEY,
    kind             TEXT    NOT NULL CHECK (kind IN ('image.import', 'driverPackage.import', 'bootImage.build', 'system.backup', 'smb.sync')),
    status           TEXT    NOT NULL CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    resource_id      TEXT,
    params           TEXT    NOT NULL DEFAULT '{}' CHECK (json_valid(params) AND json_type(params) = 'object'),
    percent          INTEGER NOT NULL DEFAULT 0 CHECK (percent BETWEEN 0 AND 100),
    message          TEXT    NOT NULL DEFAULT '',
    error            TEXT    CHECK (error IS NULL OR (json_valid(error) AND json_type(error, '$.code') = 'text')),
    cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1)),
    created_at       INTEGER NOT NULL,
    started_at       INTEGER,
    finished_at      INTEGER,
    CHECK ((status IN ('succeeded', 'failed', 'cancelled')) = (finished_at IS NOT NULL)),
    CHECK (status = 'queued' OR status = 'cancelled' OR started_at IS NOT NULL),
    CHECK ((status = 'failed') = (error IS NOT NULL))
) STRICT;
INSERT INTO jobs_new SELECT id, kind, status, resource_id, params, percent, message, error, cancel_requested, created_at, started_at, finished_at FROM jobs;
DROP TABLE jobs;
ALTER TABLE jobs_new RENAME TO jobs;
CREATE UNIQUE INDEX jobs_one_active ON jobs (resource_id)
    WHERE status IN ('queued', 'running') AND resource_id IS NOT NULL;
CREATE INDEX jobs_status ON jobs (status, id);
CREATE INDEX jobs_resource ON jobs (resource_id, id) WHERE resource_id IS NOT NULL;
CREATE INDEX jobs_finished ON jobs (finished_at) WHERE finished_at IS NOT NULL;

CREATE TABLE smb_targets (
    id                         TEXT    PRIMARY KEY,
    name                       TEXT    NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 200),
    unc_path                   TEXT    NOT NULL CHECK (length(unc_path) >= 1),
    local_path                 TEXT,
    credential_secret_id       TEXT    REFERENCES secrets (id) ON DELETE RESTRICT,
    write_credential_secret_id TEXT    REFERENCES secrets (id) ON DELETE RESTRICT,
    managed                    INTEGER NOT NULL DEFAULT 0 CHECK (managed IN (0, 1)),
    version                    INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at                 INTEGER NOT NULL,
    updated_at                 INTEGER NOT NULL
) STRICT;

CREATE TABLE smb_target_images (
    smb_target_id TEXT    NOT NULL REFERENCES smb_targets (id) ON DELETE CASCADE,
    image_id      TEXT    NOT NULL REFERENCES images (id) ON DELETE CASCADE,
    tree_id       TEXT    NOT NULL DEFAULT '',
    status        TEXT    NOT NULL CHECK (status IN ('pending', 'syncing', 'ready', 'failed')),
    job_id        TEXT,
    synced_at     INTEGER,
    error         TEXT,
    PRIMARY KEY (smb_target_id, image_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX smb_target_images_image ON smb_target_images (image_id);
CREATE INDEX profiles_smb_target ON profiles (smb_target_id) WHERE smb_target_id IS NOT NULL;
