-- The team's mailbox, "info@ / Sahipsiz" (SPEC §6.4, §8, ticket 18).

-- Who last changed a view's state of a message. The team's state is one
-- for all of YK: whoever reads, stars, archives or trashes it changes it
-- for everyone, and this says who did it last (a person's own view leaves
-- it null: the person is the view).
ALTER TABLE message_states ADD COLUMN updated_by text;

-- A message of the team's given to someone (SPEC §8): an active club
-- address and its owner when it was assigned. The assignee sees it in
-- "Benim postalarım" through an access row (via assigned) unless they saw
-- it already; the team sees "Atanan: <address>". Unassigning deletes the
-- row, and the access row with it if assigned was why they saw it. A
-- leaver's messages given to a successor (POST /v1/team/reassign) are
-- assignments too, of that reassignment (reassignment_id), and its revoke
-- takes back exactly those. A new message of an assigned conversation
-- takes its assignments over (assigned_by null: SkyMail). An assignment
-- whose address is no longer its assignee's active one counts as none
-- (the message is open again). Account erasure (ticket 20) deletes the
-- erased person's rows and nulls assigned_by.
--
-- reassignments: who gave whose mail to whom, when; revoked_at once it was
-- taken back.
CREATE TABLE reassignments (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    from_sub text NOT NULL,
    to_sub text NOT NULL,
    address text NOT NULL,
    assigned_by text,
    assigned_at timestamptz NOT NULL,
    revoked_by text,
    revoked_at timestamptz
);

CREATE TABLE assignments (
    message_id bigint NOT NULL REFERENCES messages (id) ON DELETE CASCADE,
    assignee_sub text NOT NULL,
    address text NOT NULL,
    assigned_by text,
    assigned_at timestamptz NOT NULL,
    reassignment_id bigint REFERENCES reassignments (id),
    PRIMARY KEY (message_id, assignee_sub)
);

CREATE INDEX assignments_assignee ON assignments (assignee_sub);
CREATE INDEX assignments_reassignment ON assignments (reassignment_id) WHERE reassignment_id IS NOT NULL;
