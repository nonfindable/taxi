-- +goose Up
-- Per-delivery retry bookkeeping for the broadcast Telegram fan-out. Transient send failures used to be
-- retried forever, and the same newest candidates kept blocking the queue. The worker now counts
-- attempts here, the candidate query skips rows whose next_attempt_at is in the future, and after the
-- attempt limit the delivery is given up (a broadcast_telegram_deliveries row is written).
-- Kept in sync with internal/db/broadcasts.CreateTelegramAttemptsSQL (startup repair).
CREATE TABLE IF NOT EXISTS broadcast_telegram_attempts (
    broadcast_id     TEXT NOT NULL REFERENCES broadcast_posts(id) ON DELETE CASCADE,
    chat_id          INTEGER NOT NULL,
    attempts         INTEGER NOT NULL DEFAULT 0,
    last_error       TEXT,
    next_attempt_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at       TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (broadcast_id, chat_id)
);

-- +goose Down
DROP TABLE IF EXISTS broadcast_telegram_attempts;
