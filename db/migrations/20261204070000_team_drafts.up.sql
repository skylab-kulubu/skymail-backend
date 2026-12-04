-- The team's drafts, "info@ / Sahipsiz"'s (ticket 41, SPEC §7.3, §8): a
-- draft with team and no owner is every YK member's to read, save, send and
-- delete; DK reads it. updated_by is who changed it last (made it, saved
-- it, put an attachment on it or took one off): the team's drafts show it.
-- Account erasure (ticket 20) puts the Silinmiş kullanıcı placeholder in it
-- (core's; null is no one here).
ALTER TABLE drafts ADD COLUMN updated_by text;

CREATE INDEX drafts_team ON drafts (updated_at DESC) WHERE team;
