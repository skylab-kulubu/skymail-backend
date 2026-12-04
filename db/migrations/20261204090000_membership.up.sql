-- Any Member may be given a club address (ticket 35; the club e-mail
-- decision, ADR-0100's 2026-12-03 addendum): its owner's membership is
-- core's (POST /v1/members/resolve), read when it is assigned and every
-- night for the owners of active addresses.

-- What core last said about the owner of a pending or active address; the
-- other states keep none of it (a released address has no owner to ask
-- about).
--   in_yk            the owner is in a YK root's tree; null until core was
--                    asked (an address assigned before this release)
--   owner_erasing    core is erasing the owner: the address is kept and
--                    marked until the account deletion (the Erasure command)
--                    releases it
--   owner_checked_at when core said so
ALTER TABLE addresses
    ADD COLUMN in_yk boolean,
    ADD COLUMN owner_erasing boolean NOT NULL DEFAULT false,
    ADD COLUMN owner_checked_at timestamptz,
    ADD CONSTRAINT addresses_owner_checked CHECK (
        state IN ('pending', 'active') OR (in_yk IS NULL AND NOT owner_erasing AND owner_checked_at IS NULL));

-- Until this release an address was given to a YK member only (ticket 12):
-- the owner of every pending or active one was in YK, so the first nightly
-- check asks YK about one who has left since.
UPDATE addresses SET in_yk = true WHERE state IN ('pending', 'active');

-- "X YK'dan çıktı, kulüp adresi bırakılsın mı?": leaving YK does not release
-- an address (Yusuf, 2026-12-03); the nightly check asks YK instead, once
-- per departure. A question is open until YK answers it (release: the
-- address is released; keep: it stays, and is not asked again until the
-- person comes back to YK and leaves again) or SkyMail closes it: the person
-- came back to YK (returned_to_yk), or the address was released another way
-- (address_released: YK released it, the person left UYELER, the account
-- was erased). answered_by is the YK member who answered; null when SkyMail
-- closed it. At most one open question per person and per address. Account
-- erasure turns owner_sub into the Silinmiş kullanıcı placeholder.
CREATE TABLE release_questions (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    address text NOT NULL REFERENCES addresses (address) ON DELETE RESTRICT,
    owner_sub text NOT NULL,
    opened_at timestamptz NOT NULL,
    answered_by text,
    answered_at timestamptz,
    answer text CONSTRAINT release_questions_answer
        CHECK (answer IN ('release', 'keep', 'returned_to_yk', 'address_released')),
    CONSTRAINT release_questions_answered CHECK ((answered_at IS NULL) = (answer IS NULL)),
    CONSTRAINT release_questions_answered_by CHECK (
        answered_by IS NULL OR answer IN ('release', 'keep')),
    CONSTRAINT release_questions_order CHECK (answered_at IS NULL OR answered_at >= opened_at)
);

CREATE UNIQUE INDEX release_questions_open_owner ON release_questions (owner_sub) WHERE answered_at IS NULL;
CREATE UNIQUE INDEX release_questions_open_address ON release_questions (address) WHERE answered_at IS NULL;

-- The person is told by SkyNotify when their address becomes active (it is
-- added to their account) and when it is released (taken off), to their
-- Primary e-mail; never on account erasure. Written in the transition's
-- transaction, sent by the notice worker. idempotency_key is the address,
-- the transition and its version (the address_periods row it opened or
-- closed): SkyNotify sends a key once, whatever the retries. A notice not
-- sent within 72 hours is given up. Account erasure deletes the person's
-- rows.
CREATE TABLE address_notices (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    idempotency_key text NOT NULL UNIQUE,
    kind text NOT NULL CONSTRAINT address_notices_kind CHECK (kind IN ('active', 'released')),
    address text NOT NULL,
    owner_sub text NOT NULL,
    created_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    sent_at timestamptz,
    given_up_at timestamptz,
    last_error text,
    CONSTRAINT address_notices_done CHECK (sent_at IS NULL OR given_up_at IS NULL)
);

CREATE INDEX address_notices_due ON address_notices (next_attempt_at) WHERE sent_at IS NULL AND given_up_at IS NULL;
CREATE INDEX address_notices_owner ON address_notices (owner_sub, id);

-- When a job that runs once a day last finished: the nightly membership
-- check.
CREATE TABLE job_runs (
    name text PRIMARY KEY,
    ran_at timestamptz NOT NULL
);
