-- Back to drafts with the quote in their body: a draft made since keeps its
-- text alone and is sent without a quote.
ALTER TABLE drafts DROP CONSTRAINT drafts_quote_answers;
ALTER TABLE drafts DROP COLUMN quote;
