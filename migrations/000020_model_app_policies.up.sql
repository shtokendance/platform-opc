CREATE TABLE IF NOT EXISTS model_app_policies (
    model_id     TEXT PRIMARY KEY,
    allowed_apps TEXT NOT NULL,
    updated_by   TEXT NOT NULL DEFAULT '',
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
