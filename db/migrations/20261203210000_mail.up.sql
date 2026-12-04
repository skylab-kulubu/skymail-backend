-- Reading the index (SPEC §6.4–6.5, ticket 14): each view's own state of a
-- message, and full-text search.

-- A view's state of a message: read, starred, archived, in the trash, and
-- hidden for good once the trash is emptied (SPEC §6.4: the message stays in
-- info@, only the view stops showing it). A person's view (person:<sub>) has
-- its own state; the team's (ticket 18) is one for all of YK. No row is the
-- default: unread, not starred, in its folder. Exchange's own isRead and flag
-- on info@ never change. A row exists only while the view sees the message:
-- it goes with its access row (account erasure, unassign).
CREATE TABLE message_states (
    message_id bigint NOT NULL,
    view text NOT NULL,
    read_at timestamptz,
    starred_at timestamptz,
    archived_at timestamptz,
    trashed_at timestamptz,
    hidden_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (message_id, view),
    FOREIGN KEY (message_id, view) REFERENCES access (message_id, view) ON DELETE CASCADE,
    -- Only the trash is emptied.
    CONSTRAINT message_states_hidden_trashed CHECK (hidden_at IS NULL OR trashed_at IS NOT NULL)
);

-- Emptying a view's trash.
CREATE INDEX message_states_trash ON message_states (view) WHERE trashed_at IS NOT NULL AND hidden_at IS NULL;

-- Text as search compares it: Turkish letters folded to ASCII (ç→c, ğ→g,
-- ı, I and İ→i, ö→o, ş→s, ü→u; â, î, û too), then lower-case. The folding
-- goes first, straight to lower case, so neither I nor İ meets the
-- locale's lower() (in a Turkish locale I lowers to ı).
CREATE FUNCTION skymail_fold(text) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT lower(translate(coalesce($1, ''), 'ÇĞİIÖŞÜÂÎÛçğıöşüâîû', 'cgiiosuaiucgiosuaiu')) $$;

-- An address as search finds it: whole, and in its parts (kagan.kivanc@
-- yildizskylab.com is found by kagan, kivanc and yildizskylab too).
CREATE FUNCTION skymail_address_text(text) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT coalesce($1, '') || ' ' || translate(coalesce($1, ''), '@.-_+', '     ') $$;

-- The names and addresses of a recipient list (messages.to_recipients,
-- cc_recipients: [{"name", "address"}]).
CREATE FUNCTION skymail_recipients_text(jsonb) RETURNS text
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$
        SELECT coalesce(string_agg(coalesce(r->>'name', '') || ' ' || skymail_address_text(r->>'address'), ' '), '')
        FROM jsonb_array_elements(CASE WHEN jsonb_typeof($1) = 'array' THEN $1 ELSE '[]'::jsonb END) AS r
    $$;

-- What search reads of a message (SPEC §6.5): the subject, the sender and
-- the To and Cc recipients, the plain text of the body; simple dictionary
-- (no stemming, no stop words), Turkish letters folded. Bcc is never in it:
-- only the sender may be shown a Bcc list, and a search is not to tell
-- anyone else who it was.
ALTER TABLE messages ADD COLUMN search tsvector GENERATED ALWAYS AS (
    setweight(to_tsvector('simple'::regconfig, skymail_fold(subject)), 'A')
    || setweight(to_tsvector('simple'::regconfig, skymail_fold(
        coalesce(from_name, '') || ' ' || skymail_address_text(from_address) || ' '
        || skymail_recipients_text(to_recipients) || ' ' || skymail_recipients_text(cc_recipients))), 'B')
    || setweight(to_tsvector('simple'::regconfig, skymail_fold(body_text)), 'C')
) STORED;

CREATE INDEX messages_search ON messages USING gin (search);
