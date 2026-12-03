-- Drafts (SPEC §7.3, ticket 17). A draft lives in info@'s Drafts, written
-- by Graph from its from address (attachments, large ones too, go straight
-- onto it); who owns it and what the list shows are here: the reader reads
-- no draft. A person's draft is theirs alone; the team's (team, no owner)
-- every YK member's (ticket 18).
--
-- kind: new, or a reply, a reply to all or a forward of original_id (the
-- message in the index it answers; Exchange wrote In-Reply-To and
-- References on the draft).
-- to/cc/bcc_recipients, subject, importance: what the draft says, for the
-- list (its body is in info@). attachments and size_bytes: its attachments
-- and its size with the body.
-- revision counts its changes: a save may name the revision it changes
-- (another window saved meanwhile: refused), and a send's request hash
-- names it (a draft changed after a failed send is another request).
-- send_id: its latest send, written before Graph is asked to send it. A
-- draft whose send may have gone out (any state but failed: sending too) is
-- no longer a draft: not listed, not changed, never deleted from info@
-- (where it is the sent copy). The send's record is not deleted while a
-- draft names it (RESTRICT): deleting it would make a sent message a draft
-- again, one that could be deleted.
-- body_hash: the SHA-256 of the body last written to info@ (a save with the
-- same body does not write or count it again).
CREATE TABLE drafts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    graph_id text NOT NULL UNIQUE,
    owner_sub text,
    team boolean NOT NULL DEFAULT false,
    from_address text NOT NULL,
    kind text NOT NULL CONSTRAINT drafts_kind CHECK (kind IN ('new', 'reply', 'reply_all', 'forward')),
    original_id bigint REFERENCES messages (id) ON DELETE SET NULL,
    subject text NOT NULL DEFAULT '',
    to_recipients jsonb NOT NULL DEFAULT '[]',
    cc_recipients jsonb NOT NULL DEFAULT '[]',
    bcc_recipients jsonb NOT NULL DEFAULT '[]',
    importance text NOT NULL DEFAULT 'normal' CONSTRAINT drafts_importance CHECK (importance IN ('low', 'normal', 'high')),
    attachments integer NOT NULL DEFAULT 0 CONSTRAINT drafts_attachments CHECK (attachments >= 0),
    size_bytes bigint NOT NULL DEFAULT 0 CONSTRAINT drafts_size CHECK (size_bytes >= 0),
    revision integer NOT NULL DEFAULT 1 CONSTRAINT drafts_revision CHECK (revision >= 1),
    send_id uuid REFERENCES sends (id) ON DELETE RESTRICT,
    body_hash bytea,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    CONSTRAINT drafts_owner CHECK ((team AND owner_sub IS NULL) OR (NOT team AND owner_sub IS NOT NULL))
);

CREATE INDEX drafts_by_owner ON drafts (owner_sub, updated_at DESC);

-- What Graph was asked to upload besides a send (ticket 17): a draft's
-- body when it is saved, its attachments when they are added. They count
-- against the bytes of 5 minutes (Graph counts every upload), not against
-- the mailbox's messages a minute.
ALTER TABLE send_attempts ADD COLUMN message boolean NOT NULL DEFAULT true;

-- Signatures (SPEC §7.2): a person's (person:<sub>) and the team's (team,
-- every YK member edits it). Limited HTML (bold, italic, underline, links,
-- lines), made safe on the server.
CREATE TABLE signatures (
    owner text PRIMARY KEY CONSTRAINT signatures_owner CHECK (owner = 'team' OR owner LIKE 'person:%'),
    html text NOT NULL CONSTRAINT signatures_size CHECK (octet_length(html) <= 65536),
    updated_by text,
    updated_at timestamptz NOT NULL
);
