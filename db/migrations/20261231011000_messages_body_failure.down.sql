SET lock_timeout = '5s';
ALTER TABLE messages DROP COLUMN IF EXISTS body_failure;
RESET lock_timeout;
