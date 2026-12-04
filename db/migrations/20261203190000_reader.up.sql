-- The reader of info@ (SPEC §6.1–6.3, ADR-0100 decision 5–6): who owned an
-- address when, the messages it indexed, their conversations, who sees each
-- one, and where the reader is in the mailbox.

-- When an address was whose: one row per stretch it was active for an owner.
-- A message is classified by the owner its address had when it arrived
-- (receivedDateTime), never by today's: mail that came while an address was
-- pending, released, quarantined or with an earlier owner never moves to the
-- person who has it now. active_from is when it became active (confirm-exchange,
-- or a released or available address given again); active_until when it was
-- released. owner_sub is nulled only by account erasure (ticket 20). An
-- address with a stretch is never deleted (RESTRICT): its history decides
-- where its mail fell.
CREATE TABLE address_periods (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    address text NOT NULL REFERENCES addresses (address) ON DELETE RESTRICT,
    owner_sub text,
    active_from timestamptz NOT NULL,
    active_until timestamptz,
    CONSTRAINT address_periods_order CHECK (active_until IS NULL OR active_until >= active_from)
);

-- At most one open stretch per address.
CREATE UNIQUE INDEX address_periods_open ON address_periods (address) WHERE active_until IS NULL;
CREATE INDEX address_periods_address ON address_periods (address, active_from);

-- The addresses ticket 12 made know only their latest stretch.
INSERT INTO address_periods (address, owner_sub, active_from, active_until)
SELECT address, owner_sub, greatest(assigned_at, exchange_confirmed_at),
       CASE WHEN state = 'active' THEN NULL ELSE released_at END
FROM addresses
WHERE owner_sub IS NOT NULL AND exchange_confirmed_at IS NOT NULL
  AND (state = 'active'
       OR (state IN ('released', 'available', 'removed')
           AND released_at >= greatest(assigned_at, exchange_confirmed_at)));

-- What SkyMail sent: the send UUID it puts on the message as an extended
-- property, who sent it and from which address. The reader finds the sent
-- copy by it (SPEC §6.2 step 1); ticket 15 adds the draft, the state and the
-- from check.
CREATE TABLE sends (
    id uuid PRIMARY KEY,
    sender_sub text,
    from_address text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Conversations, by In-Reply-To and References (Exchange's conversationId is
-- not used: a reply gets a new one, D2).
CREATE TABLE threads (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_message_at timestamptz NOT NULL
);

-- One row per item of info@ the reader indexed (drafts are not read). graph_id
-- is Graph's immutable id. direction is sent for an item found in Sent Items
-- (sent from info@, as itself or as a club address), received otherwise.
-- duplicate_of marks a second item of the same message (same
-- internetMessageId, direction and sender): kept so it is not read again,
-- seen by nobody. bcc_recipients is only ever on a sent item and only its
-- sender may be shown it (ticket 14). body_text is the plain text, at most
-- 100 KB, for search; the HTML body and the attachments stay in Graph.
-- hint: bcc (info@ was a Bcc, SPEC D3) or released_address (it came to an
-- address nobody had then). class sums up the access rows: person, team,
-- person_team, or none (a duplicate).
CREATE TABLE messages (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    graph_id text NOT NULL UNIQUE,
    internet_message_id text,
    duplicate_of bigint REFERENCES messages (id),
    direction text NOT NULL CONSTRAINT messages_direction CHECK (direction IN ('received', 'sent')),
    thread_id bigint NOT NULL REFERENCES threads (id),
    received_at timestamptz NOT NULL,
    subject text NOT NULL DEFAULT '',
    from_address text,
    from_name text,
    sender_address text,
    to_recipients jsonb NOT NULL DEFAULT '[]'::jsonb,
    cc_recipients jsonb NOT NULL DEFAULT '[]'::jsonb,
    bcc_recipients jsonb NOT NULL DEFAULT '[]'::jsonb,
    preview text NOT NULL DEFAULT '',
    body_text text NOT NULL DEFAULT '',
    has_attachments boolean NOT NULL DEFAULT false,
    importance text NOT NULL DEFAULT 'normal'
        CONSTRAINT messages_importance CHECK (importance IN ('low', 'normal', 'high')),
    junk boolean NOT NULL DEFAULT false,
    scl smallint,
    hint text CONSTRAINT messages_hint CHECK (hint IN ('bcc', 'released_address')),
    class text NOT NULL CONSTRAINT messages_class CHECK (class IN ('person', 'team', 'person_team', 'none')),
    send_id uuid,
    in_reply_to text,
    reference_ids text[] NOT NULL DEFAULT '{}',
    indexed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT messages_bcc_sent CHECK (direction = 'sent' OR bcc_recipients = '[]'::jsonb),
    CONSTRAINT messages_body_size CHECK (octet_length(body_text) <= 102400),
    CONSTRAINT messages_duplicate_none CHECK (duplicate_of IS NULL OR class = 'none')
);

CREATE INDEX messages_internet_message_id ON messages (internet_message_id);
CREATE INDEX messages_thread ON messages (thread_id, received_at);
CREATE INDEX messages_received ON messages (received_at);
CREATE INDEX messages_send ON messages (send_id) WHERE send_id IS NOT NULL;

-- Who sees a message: view is person:<sub> ("Benim postalarım") or team
-- ("info@ / Sahipsiz"); via is why (SPEC §6.2): sent (SkyMail's send),
-- from (sent from a club address in Outlook), to, cc, bcc (a Bcc of a
-- message sent from info@ itself, known from its sent copy), thread (a reply
-- to a message the view had), info (info@ was a recipient, or sent as
-- info@), unowned (no owner: Bcc, a released address, nobody), assigned
-- (ticket 18).
-- A view without a row does not see the message, in a conversation either.
CREATE TABLE access (
    message_id bigint NOT NULL REFERENCES messages (id) ON DELETE CASCADE,
    view text NOT NULL CONSTRAINT access_view CHECK (view = 'team' OR view ~ '^person:.+$'),
    via text NOT NULL
        CONSTRAINT access_via CHECK (via IN ('sent', 'from', 'to', 'cc', 'bcc', 'thread', 'info', 'unowned', 'assigned')),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (message_id, view)
);

CREATE INDEX access_by_view ON access (view, message_id);

-- Where the reader is, per mode (a dry run never moves the real reader).
-- opened_at: on's first poll, the opening; on reads nothing received before
-- it (info@'s past stays out of the index), and a restart keeps it. A dry
-- run indexes nothing and has none. watermark: the receivedDateTime it has
-- read up to; each poll reads from 15 minutes before it, never before the
-- opening. last_error is an HTTP status and Graph's error code, or a class
-- of failure: never an address or a subject.
CREATE TABLE reader_state (
    mailbox text NOT NULL,
    mode text NOT NULL CONSTRAINT reader_state_mode CHECK (mode IN ('dry-run', 'on')),
    opened_at timestamptz,
    watermark timestamptz,
    last_poll_at timestamptz,
    last_success_at timestamptz,
    last_error text,
    last_reconciled_at timestamptz,
    PRIMARY KEY (mailbox, mode),
    CONSTRAINT reader_state_opened_on CHECK (opened_at IS NULL OR mode = 'on')
);
