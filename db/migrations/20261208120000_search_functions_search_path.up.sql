-- skymail_recipients_text called skymail_address_text unqualified, so it
-- found it only through the caller's search_path. pg_restore (as pg_dump's
-- own SQL) runs with search_path = '' since CVE-2018-1058: the COPY of
-- messages computes the stored search column, the call failed (function
-- skymail_address_text(text) does not exist) and the nightly backup brought
-- back no messages. Pinning the function's search_path makes it independent
-- of the caller. Only the function's settings change: its body, IMMUTABLE,
-- the stored column, the index and the rows stay as they are (no rewrite).
-- skymail_fold and skymail_address_text call only pg_catalog functions, which
-- every search_path finds, and stay inlinable.
SET lock_timeout = '5s';
ALTER FUNCTION skymail_recipients_text(jsonb) SET search_path = pg_catalog, public;
RESET lock_timeout;
