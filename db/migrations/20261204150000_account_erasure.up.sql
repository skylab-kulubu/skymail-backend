-- Account erasure (ticket 20; ADR-0051, core docs/account-erasure-command.md):
-- core's Erasure command, PUT /v1/account-erasures/{request_id}. The work and
-- its receipt are one transaction; a repeat of a completed command answers
-- the receipt and does nothing again.
--   request_id    core's deletion request: the command's key
--   completed_at  when the erasure finished; null while it is under way (the
--                 person's drafts are deleted from info@ through Graph before
--                 the transaction, a few at a time when there are many, and
--                 their counts are kept here until it finishes)
--   counts        what it did, snake_case keys and whole numbers (core keeps
--                 them as the proof)
-- The table holds neither the person's subject nor an address.
CREATE TABLE account_erasure_receipts (
    request_id uuid PRIMARY KEY,
    completed_at timestamptz,
    counts jsonb NOT NULL DEFAULT '{}'::jsonb
        CONSTRAINT account_erasure_receipts_counts CHECK (jsonb_typeof(counts) = 'object')
);
