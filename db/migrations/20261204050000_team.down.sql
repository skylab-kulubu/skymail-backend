-- The access an assignment gave goes with it (and the state of it).
DELETE FROM access WHERE via = 'assigned';
DROP TABLE assignments;
DROP TABLE reassignments;
ALTER TABLE message_states DROP COLUMN updated_by;
