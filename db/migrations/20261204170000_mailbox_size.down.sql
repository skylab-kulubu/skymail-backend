DELETE FROM address_notices WHERE kind = 'mailbox_size';
ALTER TABLE address_notices
    DROP CONSTRAINT address_notices_kind,
    ADD CONSTRAINT address_notices_kind
        CHECK (kind IN ('active', 'released', 'mail_digest', 'mail_new', 'team_digest'));
DROP TABLE mailbox_size;
