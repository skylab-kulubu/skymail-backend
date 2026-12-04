-- info@'s size (ticket 20, SPEC §10, D5: a UserMailbox of 100 GB; no
-- message is ever deleted). Once a day SkyMail adds up the size of every
-- folder (Graph has no mailbox size it may read: PidTagMessageSizeExtended
-- of each folder, internal/graph/folders.go) and keeps the last
-- measurement here, for /v1/metrics on every task.
--   size_bytes       the folders' sum (a lower bound when some folders
--                    answered no size: unsized_folders)
--   quota_bytes      what it is measured against (SKYMAIL_MAILBOX_QUOTA_GB)
--   alerted_band     the warning band (a percent: the threshold, then every
--                    5 above it) YK was last told of; null while the mailbox
--                    is under the threshold. YK is told again only of a
--                    higher band, or after it went under and came back.
CREATE TABLE mailbox_size (
    mailbox text PRIMARY KEY,
    measured_at timestamptz NOT NULL,
    size_bytes bigint NOT NULL CONSTRAINT mailbox_size_bytes CHECK (size_bytes >= 0),
    quota_bytes bigint NOT NULL CONSTRAINT mailbox_size_quota CHECK (quota_bytes > 0),
    folders integer NOT NULL CONSTRAINT mailbox_size_folders CHECK (folders >= 0),
    unsized_folders integer NOT NULL CONSTRAINT mailbox_size_unsized CHECK (unsized_folders >= 0 AND unsized_folders <= folders),
    alerted_band integer CONSTRAINT mailbox_size_band CHECK (alerted_band IS NULL OR alerted_band BETWEEN 1 AND 1000)
);

-- YK is told through the notices' queue (tickets 35 and 19: the same
-- worker, Idempotency-Key and retries): mailbox_size, its variables the
-- size, the quota and the percent (no person, no mail).
ALTER TABLE address_notices
    DROP CONSTRAINT address_notices_kind,
    ADD CONSTRAINT address_notices_kind
        CHECK (kind IN ('active', 'released', 'mail_digest', 'mail_new', 'team_digest', 'mailbox_size'));
