DROP INDEX messages_search;
ALTER TABLE messages DROP COLUMN search;
DROP FUNCTION skymail_recipients_text(jsonb);
DROP FUNCTION skymail_address_text(text);
DROP FUNCTION skymail_fold(text);
DROP TABLE message_states;
