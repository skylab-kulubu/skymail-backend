DELETE FROM account_blocks WHERE reason = 'disabled';
ALTER TABLE account_blocks DROP COLUMN IF EXISTS reason;
