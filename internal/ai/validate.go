package ai

import (
	"regexp"
	"strings"
)

// LooksLikeGarbage detects model output that contains training-data artifacts
// or prompt injection patterns rather than a real summary. Small models under
// load sometimes produce this kind of garbled output.
func LooksLikeGarbage(summary string) bool {
	lower := strings.ToLower(summary)
	for _, pattern := range []string{
		"### user:",
		"### assistant:",
		"### instruction:",
		"### promotee",
		"rgb-gpt",
		"beating_json",
		"followeddit.com",
		"your assistant to solve",
		"write an extensive researcher",
	} {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// nothingToSummarize matches a reply that reports an empty input instead of
// summarizing one. Migration 0025 applies the same three patterns to the
// summaries already stored; change them together.
var nothingToSummarize = []*regexp.Regexp{
	// "The provided text contains no substantive article content ...",
	// "... does not contain any article content", "... consists solely of ...".
	// Anchored on "the provided", which a reply uses for its input and a
	// summary of real content has no reason to open with a denial about.
	regexp.MustCompile(`(?i)^\s*the provided (text|content|article|input|material)( [^.]{0,160})? (no (substantive |actual |real |meaningful )?(article |textual |written )?(content|text)|does not (contain|include|provide) (any |an |enough |sufficient )(substantive |actual |real )?(article|textual|text|content|information)|(contains|consists|includes) (only|solely|entirely))`),
	// "There is no substantive article content available to summarize."
	regexp.MustCompile(`(?i)there is no (substantive |actual |written |textual )?(article |textual )?(content|text|material|information)( available| provided| present)? to summariz`),
	// "There is no article content provided, only a title and a link."
	regexp.MustCompile(`(?i)^\s*there is no article (content|text|body)`),
}

// SaysNothingToSummarize reports whether a summarizer's reply says its input
// held no article instead of summarizing it. A model handed a body that is
// only a disclaimer, navigation or images answers this way. The reply is not
// a summary of the article, so it must not be stored as one.
func SaysNothingToSummarize(summary string) bool {
	for _, re := range nothingToSummarize {
		if re.MatchString(summary) {
			return true
		}
	}
	return false
}
