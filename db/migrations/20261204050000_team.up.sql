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
-- assignments too. Account erasure (ticket 20) deletes the erased
-- person's rows.
CREATE TABLE assignments (
    message_id bigint NOT NULL REFERENCES messages (id) ON DELETE CASCADE,
    assignee_sub text NOT NULL,
    address text NOT NULL,
    assigned_by text,
    assigned_at timestamptz NOT NULL,
    PRIMARY KEY (message_id, assignee_sub)
);

CREATE INDEX assignments_assignee ON assignments (assignee_sub);
