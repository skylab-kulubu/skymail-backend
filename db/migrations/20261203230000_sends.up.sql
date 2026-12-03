-- Sending from info@ (SPEC §7.1, ticket 15): a send's whole record. Ticket
-- 13 made the row the reader finds a sent copy by (the send UUID, who sent
-- it, from which address); now it also says how far the send got, why it
-- failed, what it held, and the request it came from, so the same request
-- never sends twice.
--
-- state:
--   sending        SkyMail is writing the draft, its attachments, sending it.
--   sent           Graph took the send (202).
--   unknown        the send got no answer that says (5xx, timeout, lost
--                  connection): the message may have gone out. The reader
--                  settles it when it finds the sent copy.
--   failed         Graph refused a step, or one failed before the send:
--                  nothing went out (error says why).
--   confirmed      the reader found the sent copy, from as expected.
--   from_mismatch  the reader found the sent copy from another address:
--                  the alarm (SPEC §7.1: sending as an alias is not
--                  documented in Graph, so every send is checked).
-- error is Graph's status and error code, or a class of failure: never an
-- address, a subject or a file name. The record holds no content: counts
-- and sizes only (the message itself is in info@).
-- idempotency_key is the client's Idempotency-Key, one per sender:
-- request_hash is what the request asked for, so a key used again for
-- another message is refused instead of answering the first.
-- attempts, last_attempt_at, retryable: a failed send whose failure was
-- passing (Graph busy or down, a timeout, the network) may be tried again
-- by the same request, at most 3 times in all, 30 s apart; any other
-- failure is only answered again.
ALTER TABLE sends
    ADD COLUMN state text NOT NULL DEFAULT 'sending'
        CONSTRAINT sends_state CHECK (state IN ('sending', 'sent', 'unknown', 'failed', 'confirmed', 'from_mismatch')),
    ADD COLUMN idempotency_key text
        CONSTRAINT sends_idempotency_key CHECK (idempotency_key IS NULL OR octet_length(idempotency_key) BETWEEN 1 AND 255),
    ADD COLUMN request_hash bytea,
    ADD COLUMN draft_id text,
    ADD COLUMN error text,
    ADD COLUMN recipients integer NOT NULL DEFAULT 0 CONSTRAINT sends_recipients CHECK (recipients >= 0),
    ADD COLUMN attachments integer NOT NULL DEFAULT 0 CONSTRAINT sends_attachments CHECK (attachments >= 0),
    ADD COLUMN size_bytes bigint NOT NULL DEFAULT 0 CONSTRAINT sends_size CHECK (size_bytes >= 0),
    ADD COLUMN sent_at timestamptz,
    ADD COLUMN checked_at timestamptz,
    ADD COLUMN message_id bigint REFERENCES messages (id) ON DELETE SET NULL,
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN attempts integer NOT NULL DEFAULT 1 CONSTRAINT sends_attempts CHECK (attempts >= 1),
    ADD COLUMN last_attempt_at timestamptz,
    ADD COLUMN retryable boolean NOT NULL DEFAULT false;

CREATE UNIQUE INDEX sends_idempotency ON sends (sender_sub, idempotency_key) WHERE idempotency_key IS NOT NULL;
-- A sender's sends of the last minute and day: the limits.
CREATE INDEX sends_sender_recent ON sends (sender_sub, created_at);

-- Every send request a person made in the last minute that SkyMail took
-- (a new send, the same one again, a retry; not the same one again while
-- it is still being sent): the per-minute limit counts them, so sending
-- the same key over and over is held like any other send. A person's rows
-- older than a minute are deleted at their next request.
CREATE TABLE send_requests (
    sender_sub text NOT NULL,
    at timestamptz NOT NULL
);

CREATE INDEX send_requests_sender ON send_requests (sender_sub, at);
