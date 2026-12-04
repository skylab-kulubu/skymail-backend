-- The club e-mail sync (ticket 32; the club e-mail design K6, K11, §5): a
-- club address stands on its owner's Keycloak account as their Club e-mail
-- (clubEmail) only while it is active. SkyMail is the source; the sync is an
-- outbox, one row per person:
--   want_address    what the account should carry: the person's active
--                   address, null once it was let go. Written in the
--                   transition's own transaction (pending → active at
--                   confirm-exchange, released or available → active when
--                   given again: the address; active → released for any
--                   reason, account erasure included: null). pending is
--                   never written.
--   want_version    how many times want_address changed: a release and a
--                   new assignment in the same minute leave the last one.
--   synced_address  what SkyMail last knows the account carries: written by
--                   the worker after Keycloak took a write or a deletion,
--                   or read by the nightly reconciliation from Keycloak's
--                   list.
--   synced_version  the want_version the worker wrote; 0 when the value was
--                   read from Keycloak instead.
--   attempts, next_attempt_at, last_error_class
--                   the worker's retries (1 minute doubling to 1 hour, or
--                   Keycloak's Retry-After) and the class of the last
--                   failure: Keycloak's problem code (address_taken, …),
--                   network, timeout, … Never an address.
--   updated_at      when want_address or synced_address last changed: a
--                   row pending (want ≠ synced) since longer than an hour
--                   is the alarm.
--   owner_erased    the person's account was erased (ticket 20): the audit
--                   lines of the deletion name the Silinmiş kullanıcı
--                   placeholder, and the row goes once Keycloak has nothing.
-- A row with nothing wanted and nothing synced is deleted.
CREATE TABLE club_email_sync (
    owner_sub text PRIMARY KEY,
    want_address text,
    want_version bigint NOT NULL DEFAULT 0,
    synced_address text,
    synced_version bigint NOT NULL DEFAULT 0,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    last_error_class text CONSTRAINT club_email_sync_error_class
        CHECK (last_error_class ~ '^[a-z][a-z0-9_]{0,63}$'),
    updated_at timestamptz NOT NULL,
    owner_erased boolean NOT NULL DEFAULT false
);

CREATE INDEX club_email_sync_due ON club_email_sync (next_attempt_at)
    WHERE want_address IS DISTINCT FROM synced_address;

-- The addresses active before this release are wanted on their owners'
-- accounts: the worker writes them once the sync is on.
INSERT INTO club_email_sync (owner_sub, want_address, want_version, next_attempt_at, updated_at)
SELECT owner_sub, address, 1, now(), now() FROM addresses
WHERE state = 'active' AND owner_sub IS NOT NULL AND owner_sub <> '00000000-0000-4000-8000-000000000000';
