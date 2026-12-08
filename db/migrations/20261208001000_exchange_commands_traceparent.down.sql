SET lock_timeout = '5s';
ALTER TABLE exchange_commands DROP COLUMN IF EXISTS traceparent;
RESET lock_timeout;
