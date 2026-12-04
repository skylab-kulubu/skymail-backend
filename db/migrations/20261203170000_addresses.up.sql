-- Club addresses (SPEC §5, ADR-0100 decision 3) and the audit log every
-- change of one is written to (SPEC §10: kept 3 years).

-- Who has which club address. The address is lower-case, on the club's
-- domain; every row has had an owner, and account erasure (ticket 20) puts
-- the Silinmiş kullanıcı placeholder in owner_sub (and assigned_by,
-- removal_requested_by) instead of the erased person.
--   pending   assigned by YK, not yet an alias in Exchange
--   active    an alias in Exchange; a YK member said so (confirm-exchange)
--   released  the owner left YK or YK let it go: the alias stays in Exchange,
--             mail to it is unowned and nobody else gets it until
--             quarantine_until (12 months); the same person may take it back
--   available the quarantine is over: anyone may be given it
--   removed   YK had the alias taken off Exchange: mail to it bounces
-- removal_requested_at marks a released or available address whose alias YK
-- asked to be taken off; the wizard's exchange plan lists it until
-- confirm-removed.
-- previous is the row as it was before an address with a history (released,
-- available, removed) was given again and went back to pending: cancelling
-- that assignment restores it, quarantine and removal request included, so a
-- cancel never frees an address its quarantine still holds. It is kept only
-- while pending.
CREATE TABLE addresses (
    address text PRIMARY KEY
        CONSTRAINT addresses_club_domain
        CHECK (address ~ '^[a-z0-9]+([.-][a-z0-9]+)*@yildizskylab\.com$'
               AND length(address) <= 64 + length('@yildizskylab.com')),
    owner_sub text,
    state text NOT NULL
        CONSTRAINT addresses_state
        CHECK (state IN ('pending', 'active', 'released', 'available', 'removed')),
    assigned_by text NOT NULL,
    assigned_at timestamptz NOT NULL,
    exchange_confirmed_at timestamptz,
    released_at timestamptz,
    quarantine_until timestamptz,
    removal_requested_at timestamptz,
    removal_requested_by text,
    removed_at timestamptz,
    previous jsonb,
    CONSTRAINT addresses_previous_pending CHECK (previous IS NULL OR state = 'pending'),
    CONSTRAINT addresses_owned CHECK (state NOT IN ('pending', 'active', 'released') OR owner_sub IS NOT NULL),
    CONSTRAINT addresses_active_confirmed CHECK (state <> 'active' OR exchange_confirmed_at IS NOT NULL),
    CONSTRAINT addresses_released_quarantined CHECK (state <> 'released' OR (released_at IS NOT NULL AND quarantine_until IS NOT NULL)),
    CONSTRAINT addresses_removed_at CHECK (state <> 'removed' OR removed_at IS NOT NULL),
    CONSTRAINT addresses_removal_request CHECK (
        (removal_requested_at IS NULL) = (removal_requested_by IS NULL)
        AND (removal_requested_at IS NULL OR state IN ('released', 'available', 'removed')))
);

-- One pending or active address per person.
CREATE UNIQUE INDEX addresses_one_live_per_owner ON addresses (owner_sub) WHERE state IN ('pending', 'active');
-- The nightly end of quarantines.
CREATE INDEX addresses_quarantine ON addresses (quarantine_until) WHERE state = 'released';

-- What changed, who changed it and when. actor_sub is null for SkyMail
-- itself (the nightly jobs).
CREATE TABLE audit_log (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at timestamptz NOT NULL DEFAULT now(),
    actor_sub text,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX audit_log_at ON audit_log (at);
CREATE INDEX audit_log_target ON audit_log (target, at);
