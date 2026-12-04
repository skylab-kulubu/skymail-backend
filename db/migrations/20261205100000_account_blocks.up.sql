-- The account access gate (internal/accessgate; README "Hesap erişim kapısı"):
-- the people whose account core is erasing. A row is written when core.account.
-- erasure_started arrives on skymail.core or when core's Erasure command
-- reaches SkyMail, whichever is first; /v1 refuses its subject from then on,
-- whatever token they hold. An erasure is not undone and a Keycloak subject
-- is never given again: a row has no end.
--
--   * sub_digest: SHA-256 of the person's Keycloak subject (as core's account
--     access markers): the erasure leaves the subject itself nowhere.
--   * source: what wrote it first (core_event, erasure_command).
--   * blocked_at: when.
--
-- No name, no address.
CREATE TABLE account_blocks (
    sub_digest bytea PRIMARY KEY CHECK (octet_length(sub_digest) = 32),
    source text NOT NULL CHECK (source IN ('core_event', 'erasure_command')),
    blocked_at timestamptz NOT NULL
);
