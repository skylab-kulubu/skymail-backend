DROP INDEX address_notices_owner_kind;
DELETE FROM address_notices WHERE kind NOT IN ('active', 'released');
ALTER TABLE address_notices
    DROP CONSTRAINT address_notices_variables,
    DROP CONSTRAINT address_notices_address,
    DROP COLUMN variables,
    ALTER COLUMN address SET NOT NULL,
    DROP CONSTRAINT address_notices_kind,
    ADD CONSTRAINT address_notices_kind CHECK (kind IN ('active', 'released'));
DROP TABLE notification_settings;
