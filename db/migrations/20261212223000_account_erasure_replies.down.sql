-- Stop producers and drain the relay before rolling back the schema.
SET lock_timeout = '5s';
DO $$
BEGIN
    LOCK TABLE account_erasure_replies IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM account_erasure_replies) THEN
        RAISE EXCEPTION 'erasure replies still pending';
    END IF;
    DROP TABLE account_erasure_replies;
END;
$$;
RESET lock_timeout;
