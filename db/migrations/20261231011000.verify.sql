SELECT CASE WHEN EXISTS (
    SELECT 1 FROM pg_attribute
    WHERE attrelid = to_regclass('public.messages') AND attname = 'body_failure' AND NOT attisdropped
) THEN 1 ELSE 0 END;
