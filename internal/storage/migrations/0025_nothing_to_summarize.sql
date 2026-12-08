-- +goose Up
-- A summarizer handed a body with no article in it (an affiliate disclaimer,
-- navigation, a title and a link, images) replies that there is nothing to
-- summarize. Until now that reply was stored as the article's summary, shown
-- to readers and prefixed to its embedding chunks. The pipeline now records a
-- skip marker instead (ai.SaysNothingToSummarize); this converts the replies
-- already stored. The three patterns are the ones in internal/ai/validate.go.
--
-- The reply text is not kept here. Where the model call was recorded, it is
-- still in model_outputs.
UPDATE article_summaries
SET ai_summary = '', skip_reason = 'model reported nothing to summarize'
WHERE ai_summary ~* '^\s*the provided (text|content|article|input|material)( [^.]{0,160})? (no (substantive |actual |real |meaningful )?(article |textual |written )?(content|text)|does not (contain|include|provide) (any |an |enough |sufficient )(substantive |actual |real )?(article|textual|text|content|information)|(contains|consists|includes) (only|solely|entirely))'
   OR ai_summary ~* 'there is no (substantive |actual |written |textual )?(article |textual )?(content|text|material|information)( available| provided| present)? to summariz'
   OR ai_summary ~* '^\s*there is no article (content|text|body)';

-- A converted row that was current stays current, as a skip marker, even where
-- the article has summary text from an earlier generation. Elsewhere a skip
-- marker never displaces text; here the earlier text is the problem. Checked
-- against the 160 such articles in production before this was written: nearly
-- all of the earlier summaries came from a smaller model that, given the same
-- empty body, described the title or invented an article to go with it.

-- +goose Down
-- A data cleanup: the replies it removed are not restored.
SELECT 1;
