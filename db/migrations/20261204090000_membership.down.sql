DROP TABLE job_runs;
DROP TABLE address_notices;
DROP TABLE release_questions;
ALTER TABLE addresses
    DROP CONSTRAINT addresses_owner_checked,
    DROP COLUMN owner_checked_at,
    DROP COLUMN owner_erasing,
    DROP COLUMN in_yk;
