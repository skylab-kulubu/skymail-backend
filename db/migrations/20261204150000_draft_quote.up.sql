-- A reply's or a forward's draft no longer has the original quoted in its
-- body (ticket 24, the Gmail way): the draft keeps the person's text, and
-- the quote goes below it in info@ just before it is sent. quote says what
-- goes then: none, reply (a reply or a reply to all) or forward; the
-- message is original_id. No mail content is kept here.
--
-- none is also a draft whose body has its quote already: one made before
-- this migration (the default), and one whose send put the quote in its
-- body and failed without taking it off again (sent as info@ has it, never
-- quoted twice). While a send is being made the draft says none: the quote
-- is going into its body; a send that fails takes it off and says the
-- draft's quote again.
ALTER TABLE drafts ADD COLUMN quote text NOT NULL DEFAULT 'none'
    CONSTRAINT drafts_quote CHECK (quote IN ('none', 'reply', 'forward'));

ALTER TABLE drafts ADD CONSTRAINT drafts_quote_answers CHECK (quote = 'none' OR kind <> 'new');
