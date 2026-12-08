-- The trace of the request that wrote an Exchange command (the platform's
-- observability contract, §2.3): the W3C traceparent of the span the row
-- was written in, so the relay's message carries it (cloudEvents_traceparent)
-- and the worker's work and its result continue that trace, rather than the
-- chain breaking at the database. Null for a row written outside a request
-- (the sweeper) and for the rows before this column.
SET lock_timeout = '5s';
ALTER TABLE exchange_commands
    ADD COLUMN traceparent text CHECK (length(traceparent) <= 128);
RESET lock_timeout;
