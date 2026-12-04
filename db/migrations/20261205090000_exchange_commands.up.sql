-- The Exchange commands (hub ticket 10, e-skylab ADR 0104): SkyMail's outbox
-- of the commands the Exchange worker applies to info@ (add a club address
-- as an alias, take one off), and their record. A row is written in the same
-- transaction as the address's transition (EXCHANGE_ALIAS_MODE=auto only):
--
--   * id: the command's CloudEvents id and AMQP message-id; the same on
--     every publish.
--   * address, operation (add | remove), version: the address's command
--     sequence (1, 2, …); its result carries the version back, and a result
--     of an older version is only recorded.
--   * state: pending (to publish) → published (the broker confirmed it) →
--     succeeded | failed (the worker's result) | expired (expires_at passed
--     with no result: the worker does not apply it any more) | superseded
--     (taken back before it was published, or a YK member confirmed by hand).
--     The relay publishes only an address's oldest unfinished command.
--   * created_at, expires_at (created_at + 3 h).
--   * attempts, next_attempt_at, last_error: the relay's tries (a growing
--     wait, 1 s to 5 min; last_error is a failure label, never a text).
--   * published_at; already, reason, result_at: the result.
--
-- The address is the club address SkyMail keeps in addresses anyway. The
-- command on RabbitMQ carries only its id, version and expiry (the claim
-- check, e-skylab ADR 0104): the worker reads the address here through GET
-- /v1/exchange-commands/{id} while the command is live. Finished rows older than 90 days
-- go (the sweeper), but an address's latest row stays.
CREATE TABLE exchange_commands (
    id uuid PRIMARY KEY,
    address text NOT NULL CHECK (length(address) BETWEEN 3 AND 320),
    operation text NOT NULL CHECK (operation IN ('add', 'remove')),
    version bigint NOT NULL CHECK (version >= 1),
    state text NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'published', 'succeeded', 'failed', 'expired', 'superseded')),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    attempts integer NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    last_error text,
    published_at timestamptz,
    already boolean,
    reason text,
    result_at timestamptz,
    finished_at timestamptz,
    CONSTRAINT exchange_commands_address_version UNIQUE (address, version),
    CONSTRAINT exchange_commands_finished CHECK ((state IN ('pending', 'published')) = (finished_at IS NULL))
);

-- The relay's due rows.
CREATE INDEX exchange_commands_due_idx ON exchange_commands (next_attempt_at) WHERE state = 'pending';
-- The live rows (an address's order, the sweeper's expiry).
CREATE INDEX exchange_commands_live_idx ON exchange_commands (address, version) WHERE state IN ('pending', 'published');
