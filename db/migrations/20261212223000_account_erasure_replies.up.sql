-- A confirmed reply is removed only after the broker takes it. The body
-- carries the request ID, completion time and counts, never the subject.
-- skykit-go/events/outbox.Schema, independent of exchange_commands.
SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS "account_erasure_replies" (
    id UUID PRIMARY KEY,
    routing_key TEXT NOT NULL CHECK (length(routing_key) <= 255 AND routing_key ~ '^[a-z0-9]+([._-][a-z0-9]+)*$'),
    type TEXT NOT NULL CHECK (length(type) <= 255 AND type ~ '^[a-z0-9]+([._-][a-z0-9]+)*$'),
    body BYTEA NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 65536),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    last_error TEXT CHECK (last_error IS NULL OR length(last_error) <= 100)
);

CREATE INDEX IF NOT EXISTS "account_erasure_replies_due_idx" ON "account_erasure_replies" (next_attempt_at, created_at);

RESET lock_timeout;
