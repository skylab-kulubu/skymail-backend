-- The team's mailbox, "info@ / Sahipsiz" (SPEC §6.4, §8, ticket 18).

-- Who last changed a view's state of a message. The team's state is one
-- for all of YK: whoever reads, stars, archives or trashes it changes it
-- for everyone, and this says who did it last (a person's own view leaves
-- it null: the person is the view).
ALTER TABLE message_states ADD COLUMN updated_by text;

-- A message given to someone (SPEC §8): an active club address and its
-- owner, and the stretch (address_periods) it was active in when it was
-- given. The assignee sees it in "Benim postalarım" through an access row
-- (via assigned) unless they saw it already; the team sees "Atanan:
-- <address>". An assignment counts only while that stretch is open: once
-- the address is released it counts as none (the message is open again,
-- and its access row no longer opens it in the person's own view), and it
-- does not count again when the same person gets the address back (a new
-- stretch): only a new assignment does.
--
-- A reply the team sees to an assigned message takes the assignment over
-- (inherited, with the same stretch and reassignment; origin_message_id is
-- the message given): the assignee's access to it is via assigned too, so
-- taking the assignment back takes the ones inherited from it. A leaver's messages given to a successor (POST
-- /v1/team/reassign) are assignments of that reassignment
-- (reassignment_id), and its revoke takes back exactly those. Account
-- erasure (ticket 20) deletes the erased person's assignments and the
-- reassignments they left or took over, and puts the Silinmiş kullanıcı
-- placeholder in assigned_by and revoked_by (and message_states.updated_by)
-- where they did it (core's placeholder: null is SkyMail itself here).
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
    period_id bigint NOT NULL REFERENCES address_periods (id),
    inherited boolean NOT NULL DEFAULT false,
    reassignment_id bigint REFERENCES reassignments (id),
    origin_message_id bigint REFERENCES messages (id) ON DELETE CASCADE,
    PRIMARY KEY (message_id, assignee_sub)
);

CREATE INDEX assignments_assignee ON assignments (assignee_sub);
CREATE INDEX assignments_reassignment ON assignments (reassignment_id) WHERE reassignment_id IS NOT NULL;
CREATE INDEX assignments_origin ON assignments (origin_message_id, assignee_sub) WHERE origin_message_id IS NOT NULL;
