-- The mailbox's own limits (ticket 40, SPEC §7.1, D5): info@ is everyone's,
-- and so are its limits. Exchange takes 30 messages a minute from a
-- mailbox, Graph 150 MB of uploads in 5 minutes, and the tenant sends to at
-- most 10 000 recipients outside it in 24 hours (TERRL), SkyNotify's
-- mailboxes included: over it, no mailbox of the tenant sends out for a day.
--
-- external_recipients: the send's recipients outside the club's domain (the
-- mailbox's own addresses, info@ and the club addresses, are inside it): the
-- 24 hours of the tenant count these.
ALTER TABLE sends
    ADD COLUMN external_recipients integer NOT NULL DEFAULT 0
        CONSTRAINT sends_external_recipients CHECK (external_recipients >= 0 AND external_recipients <= recipients);

-- Everyone's sends of the last 24 hours that may have gone out: the
-- mailbox's external recipients.
CREATE INDEX sends_attempted ON sends ((coalesce(last_attempt_at, created_at))) WHERE state <> 'failed';

-- Every time Graph was asked to take a send (a new send, a retry), with
-- what it uploaded (body and attachments as they went: an attachment under
-- 3 MB in base64, a larger one as it is): the mailbox's messages a minute,
-- and the bytes of 5 minutes, a person's and the mailbox's. A failed try
-- counts too: Graph counts the upload, not the send. Rows older than 5
-- minutes are deleted at the next send.
CREATE TABLE send_attempts (
    sender_sub text NOT NULL,
    at timestamptz NOT NULL,
    bytes bigint NOT NULL CONSTRAINT send_attempts_bytes CHECK (bytes >= 0)
);

CREATE INDEX send_attempts_at ON send_attempts (at);
