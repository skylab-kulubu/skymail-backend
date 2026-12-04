-- New mail notices (ticket 19; SPEC §9): a person is told of their unread
-- mail through SkyNotify, to their Primary e-mail, as they chose: once a day
-- (daily, the default), at most every 10 minutes (instant) or never (off).
-- YK is told once a day what waits in info@ / Sahipsiz.

-- What a person chose, and where their notices stand. A person without a
-- row gets the default (daily). The person's account erasure deletes it.
--   mode             daily, instant or off
--   mode_set_at      when the person chose it; null: never chosen
--   notified_through the latest moment (the database's clock, as
--                    access.created_at) whose mail a notice covered: a
--                    notice tells of what the person's view got after it
--   last_instant_at  when the latest instant notice was queued: the next
--                    one waits 10 minutes after it
CREATE TABLE notification_settings (
    owner_sub text PRIMARY KEY,
    mode text NOT NULL DEFAULT 'daily'
        CONSTRAINT notification_settings_mode CHECK (mode IN ('daily', 'instant', 'off')),
    mode_set_at timestamptz,
    notified_through timestamptz,
    last_instant_at timestamptz
);

-- The notices go through the address notices' queue (ticket 35): the same
-- worker, Idempotency-Key, retries and order per person. A mail notice
-- carries no address; its variables (counts, and for a person's notice the
-- sender and subject of their newest unread conversations: never a body or
-- an attachment) are what SkyNotify renders, kept only until it is sent or
-- given up.
--   mail_digest  the person's daily digest (skymail.digest)
--   mail_new     the person's instant notice (skymail.new)
--   team_digest  YK's daily count of info@ / Sahipsiz (skymail.team-digest)
ALTER TABLE address_notices
    DROP CONSTRAINT address_notices_kind,
    ADD CONSTRAINT address_notices_kind
        CHECK (kind IN ('active', 'released', 'mail_digest', 'mail_new', 'team_digest')),
    ALTER COLUMN address DROP NOT NULL,
    ADD COLUMN variables jsonb,
    ADD CONSTRAINT address_notices_address
        CHECK ((address IS NOT NULL) = (kind IN ('active', 'released'))),
    ADD CONSTRAINT address_notices_variables
        CHECK (variables IS NULL OR kind NOT IN ('active', 'released'));

-- A newer notice of the same kind gives up the person's unsent one.
CREATE INDEX address_notices_owner_kind ON address_notices (owner_sub, kind)
    WHERE sent_at IS NULL AND given_up_at IS NULL;
