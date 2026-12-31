-- Why a message was indexed without its body: Graph kept refusing it (its
-- status and error code, such as "graph: 400 ErrorInvalidRequest"; never
-- anything of the message). Null when the body was read, and for every row
-- before this column. The rows that have it are the ones whose body can be
-- read again, by graph_id.
SET lock_timeout = '5s';
ALTER TABLE messages ADD COLUMN body_failure text;
RESET lock_timeout;
