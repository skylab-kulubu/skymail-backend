SET lock_timeout = '5s';
ALTER FUNCTION skymail_recipients_text(jsonb) RESET search_path;
RESET lock_timeout;
