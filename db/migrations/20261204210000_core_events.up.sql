-- core's events SkyMail consumed (ADR-0071 and its 2026-12-04 addendum,
-- docs/core-events.md): one row per event handled, written in the same
-- transaction as the handler's own writes; a repeat delivery of the same
-- (source, id) finds the row and has no second effect. core's own table,
-- as it is (core-backend migration 20261021153000).
--
--   * consumer: the consumer's name, its queue (skymail.core).
--   * source, event_id: the CloudEvents source and id.
--   * processed_at: when it was handled; a row goes after 30 days (the
--     hourly cleanup of internal/events): longer than the DLQ (14 days)
--     keeps a copy.
--
-- Ids only, no personal data.
CREATE TABLE consumed_events (
    consumer text NOT NULL CHECK (length(consumer) BETWEEN 1 AND 100),
    source text NOT NULL CHECK (length(source) BETWEEN 1 AND 255),
    event_id text NOT NULL CHECK (length(event_id) BETWEEN 1 AND 255),
    processed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT consumed_events_pkey PRIMARY KEY (consumer, source, event_id)
);

CREATE INDEX consumed_events_processed_at_idx ON consumed_events (processed_at);
