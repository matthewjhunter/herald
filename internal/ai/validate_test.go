package ai

import "testing"

func TestLooksLikeGarbage(t *testing.T) {
	garbage := []string{
		"### User: Write me a poem about cats",
		"### Assistant: Here is the answer",
		"### Instruction: Follow these steps",
		"some text ### Promotee'' more garbage",
		"RGB-GPT-Juneau.com/Craft a detailed analysis",
		"to beating_json|> more text",
		"followeddit.com/questions stuff",
		"your assistant to solve itinerantly",
		"Write an extensive researcher in New York",
	}
	for _, s := range garbage {
		if !LooksLikeGarbage(s) {
			t.Errorf("expected garbage: %q", s)
		}
	}

	clean := []string{
		"The Federal Reserve held interest rates steady amid mixed economic signals.",
		"A new study suggests that coffee consumption may reduce the risk of heart disease.",
		"The user reported the bug to the assistant manager.",
	}
	for _, s := range clean {
		if LooksLikeGarbage(s) {
			t.Errorf("false positive on clean text: %q", s)
		}
	}
}

func TestSaysNothingToSummarize(t *testing.T) {
	// Replies the summarizer has given for a body that is only an affiliate
	// disclaimer, a title and a link, or images.
	nothing := []string{
		"The provided text contains no substantive article content to summarize. It consists only of a title and a disclaimer.",
		"The provided text does not contain any article content to summarize.",
		"The provided text does not contain an article to summarize. It only contains a disclosure.",
		"The provided text contains only website navigation menus, links to various news categories, and advertisements.",
		"The provided content consists solely of an image link and basic HTML structure. There is no textual information present.",
		"The provided content consists of a collection of images and does not contain any textual information.",
		"The provided article contains no substantive text or information beyond a title and website metadata.",
		"The provided text consists of a title and a link regarding a news cycle. There is no substantive article content available to summarize.",
		"The provided content is a title and link to an external article. There is no article content to summarize.",
		"There is no article content provided, only a title and a link.",
		"  the provided text contains no article content to summarize, as it consists only of image metadata.",
	}
	for _, s := range nothing {
		if !SaysNothingToSummarize(s) {
			t.Errorf("expected a nothing-to-summarize reply: %q", s)
		}
	}

	// Real summaries, including ones that talk about "the provided text" and
	// ones whose subject happens to be an absence.
	summaries := []string{
		"The provided text contains excerpts from the Lord's Prayer, accompanied by a brief reflection.",
		"The provided text features a social media post criticizing Susan Collins.",
		"The provided content consists of a social media post directed at Senator Thune.",
		"The article argues that there is no true spiritual relationship between the two faiths.",
		"The post notes that the chief executive's annual salary is only $54,000 according to recent filings.",
		"The Senate approved a deal that does not include any of the demands Democrats placed on the agency.",
		"The bill contains no new funding, and consists only of extensions to existing programs.",
		"Officials said there is no information available about the cause of the fire.",
		"",
	}
	for _, s := range summaries {
		if SaysNothingToSummarize(s) {
			t.Errorf("false positive on a real summary: %q", s)
		}
	}
}
