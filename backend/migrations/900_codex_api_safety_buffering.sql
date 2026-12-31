-- One row for every Codex API answer that came back with a success status:
-- whether the upstream named a faster model for it in
-- x-codex-safety-buffering-faster-model. It names one for the larger models, so
-- an answer without it may have come from the faster model itself.
CREATE TABLE IF NOT EXISTS codex_api_safety_buffering (
    id           BIGSERIAL PRIMARY KEY,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    account_id   BIGINT      NOT NULL,
    model        TEXT        NOT NULL,
    transport    TEXT        NOT NULL,
    faster_model TEXT        NOT NULL DEFAULT '',
    expected     BOOLEAN     NOT NULL,
    dropped      BOOLEAN     NOT NULL DEFAULT FALSE,
    request_id   TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_codex_api_safety_buffering_created_at
    ON codex_api_safety_buffering (created_at);
