package feeds

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	readability "codeberg.org/readeck/go-readability/v2"
	"github.com/go-shiori/dom"
	"golang.org/x/net/html"
)

// skipFullTextRe matches URLs that readability cannot usefully process, or
// whose page is not an article: video shorts, and Amazon product pages, which
// link-blog affiliate posts point at and which extract as a product listing
// and its reviews. Articles and linked posts matching this pattern are
// silently skipped rather than logged as failures. The Amazon match is
// anchored at the scheme so a path mentioning amazon.com, or an aws.amazon.com
// post, is not caught.
var skipFullTextRe = regexp.MustCompile(
	`(?i)(youtube\.com/shorts/|youtu\.be/|://(www\.|smile\.)?amazon\.[a-z.]+/|://amzn\.(to|com)/|://a\.co/)`,
)

// imageURLRe matches URLs ending in common image file extensions.
// These are never useful targets for readability extraction.
var imageURLRe = regexp.MustCompile(
	`(?i)\.(jpe?g|png|gif|webp|svg|bmp|ico|avif|tiff?)(\?[^"]*)?$`,
)

// emailRe matches both standard email addresses and the obfuscated "user at
// domain dot com" style commonly used in blog contact sidebars to deter scrapers.
var emailRe = regexp.MustCompile(
	`(?i)\b[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}\b` +
		`|\b\S+\s+at\s+\S+\s+dot\s+\S+\b` +
		`|\b\S+\s+at\s+[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}\b`,
)

// minTextChars is the minimum number of non-whitespace, non-tag characters in
// feed content before we consider it complete. Content shorter than this is
// treated as a truncated excerpt.
const minTextChars = 500

// imagePostMaxCaptionChars is the most visible text a feed body may carry
// alongside its images and still count as an image post -- a caption, not a
// teaser. It matches minProseChars in internal/pipeline, the bound below
// which the summarizer skips a body as having nothing to say.
const imagePostMaxCaptionChars = 100

// syndicationFooterRes match the trailing boilerplate that feed plugins append
// to each item: WordPress/Yoast's "The post X appeared first on Y." and the
// "continue reading" links that stand in for the body of an excerpt. Each is
// anchored to the end of the text, and the run after "on" may not contain a
// comma or sentence-ending punctuation, so ordinary prose that happens to use
// the same words ("The post office appeared first on the left, then the
// courthouse.") is left alone.
var syndicationFooterRes = []*regexp.Regexp{
	regexp.MustCompile(`(?is)\s*the\s+(?:post|article|story)\b[^!?]{0,200}?\bappeared\s+first\s+on\b[^.,!?]{1,80}[.!?]?\s*$`),
	regexp.MustCompile(`(?is)\s*(?:this|the)\s+(?:post|article|story)\b[^!?]{0,200}?\bfirst\s+appeared\s+on\b[^.,!?]{1,80}[.!?]?\s*$`),
	regexp.MustCompile(`(?is)\s*(?:continue\s+reading|read\s+(?:more|the\s+(?:full|rest)))[^.!?]{0,60}\s*$`),
}

// stripSyndicationFooter removes trailing feed boilerplate from plain text,
// returning what is left. Footers stack (a "continue reading" link above the
// "appeared first on" line), so it strips until nothing more matches.
func stripSyndicationFooter(plain string) string {
	for range len(syndicationFooterRes) + 1 {
		stripped := plain
		for _, re := range syndicationFooterRes {
			stripped = re.ReplaceAllString(stripped, "")
		}
		if stripped == plain {
			return plain
		}
		plain = stripped
	}
	return plain
}

// fullTextFetchDelay controls the random delay range before each full-text
// fetch. Set to 0 in tests to avoid unnecessary waits.
var fullTextFetchDelay = 4000 // max additional milliseconds (base is 1s)

// Full-text outcomes, recorded on the article alongside full_text_fetched.
//
// The flag is set before the fetch and whatever happens, so that one bad
// article cannot stall the queue -- which means the flag alone cannot tell a
// success from a rejection. These say which. A heuristic that turns an article
// away is now a queryable decision rather than a log line in a container that
// rotates, and "re-run everything the old contact-page rule rejected" is a
// WHERE clause.
const (
	resultReplaced          = "replaced"            // full text stored
	resultLinked            = "linked"              // linked-article text stored
	resultNotTruncated      = "not_truncated"       // feed content was already complete
	resultNoURL             = "no_url"              // nothing to fetch
	resultSkipped           = "skipped"             // URL readability cannot use
	resultCancelled         = "cancelled"           // context ended mid-pass
	resultFetchFailed       = "fetch_failed"        // retrieval or parse error
	resultLinkedFetchFailed = "linked_fetch_failed" // same, for the linked article
	resultTooShort          = "too_short"           // gained too little over the feed
	resultContactPage       = "contact_page"        // looked like a contact/sidebar page
	resultNoOverlap         = "no_overlap"          // no phrase overlap with the feed body
	resultStoreFailed       = "store_failed"        // extraction was good, the write was not
)

// fullTextResults is every outcome the pass can record. Migration 0018
// documents this vocabulary in a column comment so anyone querying the column
// can discover the values without reading Go, and
// TestFullTextResultsMatchMigration keeps the two from drifting -- a
// documented value the code never writes, or a written value the
// documentation omits, are both ways for a later query to silently miss rows.
var fullTextResults = []string{
	resultReplaced, resultLinked, resultNotTruncated, resultNoURL,
	resultSkipped, resultCancelled, resultFetchFailed, resultLinkedFetchFailed,
	resultTooShort, resultContactPage, resultNoOverlap, resultStoreFailed,
}

// FetchFullTextForArticles fetches the full article body for any recently
// ingested articles whose feed content appears truncated. Each article is
// marked as processed (full_text_fetched = 1) exactly once regardless of
// outcome, so failures are not retried on the next cycle.
//
// Returns the number of articles whose content was successfully updated.
func (f *Fetcher) FetchFullTextForArticles(ctx context.Context) (int, error) {
	articles, err := f.store.GetArticlesNeedingFullText(50)
	if err != nil {
		return 0, fmt.Errorf("get articles needing full text: %w", err)
	}

	updated := 0
	for _, article := range articles {
		if ctx.Err() != nil {
			break
		}

		// Always mark processed so we never re-check this article -- with the
		// reason, so "processed" and "rejected" stay distinguishable.
		markDone := func(result string) { f.store.MarkArticleFullTextFetched(article.ID, result) } //nolint:errcheck

		if !isTruncated(article.Content) {
			markDone(resultNotTruncated)
			continue
		}
		if article.URL == "" {
			markDone(resultNoURL)
			continue
		}
		// Random delay (1-5s) before each fetch to avoid hammering sites
		// immediately after loading the feed.
		if fullTextFetchDelay > 0 {
			delay := time.Duration(1000+rand.IntN(fullTextFetchDelay)) * time.Millisecond
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				markDone(resultCancelled)
				continue
			}
		}

		// Link-blog posts (e.g. Instapundit) are intentionally short: just a
		// linked headline. Fetch readability from the linked article, not the
		// blog post page (which yields only boilerplate like affiliate notices).
		if linkedURL := extractLinkPostURL(article.Content, article.URL); linkedURL != "" {
			if skipFullTextRe.MatchString(linkedURL) {
				markDone(resultSkipped)
				continue
			}
			full, err := fetchReadableContent(ctx, f.client, linkedURL)
			if err != nil {
				markDone(resultLinkedFetchFailed)
				f.log().Warn("linked-article fetch failed", "article", article.ID, "url", linkedURL, "err", err)
				continue
			}
			switch {
			case textLength(full) < 300:
				markDone(resultTooShort)
			case looksLikeContactPage(full):
				markDone(resultContactPage)
			default:
				if err := f.store.UpdateArticleLinkedContent(article.ID, linkedURL, sanitizeText(full)); err != nil {
					f.log().Error("storing linked content failed", "article", article.ID, "err", err)
					markDone(resultStoreFailed)
				} else {
					markDone(resultLinked)
					updated++
				}
			}
			continue
		}

		if skipFullTextRe.MatchString(article.URL) {
			markDone(resultSkipped)
			continue
		}
		full, err := fetchReadableContent(ctx, f.client, article.URL)
		if err != nil {
			markDone(resultFetchFailed)
			f.log().Warn("full-text fetch failed", "article", article.ID, "url", article.URL, "err", err)
			continue
		}

		// Only replace content if we got substantially more than the feed
		// provided -- at least 300 chars more text, or the post's images -- and
		// it doesn't look like a contact/sidebar page that readability mistook
		// for the article body.
		if textLength(full) < textLength(article.Content)+300 && !gainsImages(article.Content, full) {
			markDone(resultTooShort)
			continue
		}
		if looksLikeContactPage(full) {
			markDone(resultContactPage)
			f.log().Info("rejecting full text: looks like a contact page", "article", article.ID, "url", article.URL)
			continue
		}
		if !feedContentOverlaps(article.Content, full) {
			markDone(resultNoOverlap)
			f.log().Info("rejecting full text: no phrase overlap with the feed content (likely sidebar)", "article", article.ID, "url", article.URL)
			continue
		}
		if err := f.store.UpdateArticleContent(article.ID, sanitizeText(full)); err != nil {
			markDone(resultStoreFailed)
			f.log().Error("storing full text failed", "article", article.ID, "err", err)
		} else {
			markDone(resultReplaced)
			updated++
		}
	}

	return updated, nil
}

// isTruncated returns true when content looks like a feed summary/excerpt
// rather than a complete article body.
func isTruncated(content string) bool {
	plain := strings.TrimRight(stripTags(content), " \t\n\r")

	// Explicit truncation markers are a definitive signal regardless of length.
	for _, suffix := range []string{"...", "…", "[…]", "[ ... ]", "[read more]", "[continue reading]"} {
		if strings.HasSuffix(strings.ToLower(plain), suffix) {
			return true
		}
	}

	// A syndication footer settles the question of whether short content is a
	// deliberate short post: the plugin that appends it is serving an excerpt,
	// and the footer's own terminal period is what used to make a body of pure
	// boilerplate look like a finished sentence. Judge the remainder instead.
	// Full-content feeds carry the same footer, so the length test still
	// decides -- only the "ends with punctuation" credit is withdrawn.
	if core := strings.TrimSpace(stripSyndicationFooter(plain)); len(core) < len(plain) {
		return textLength(core) < minTextChars
	}

	// A post that is its images, with at most a caption, is complete as the
	// feed delivers it. There is no more text on the page to get, and asking
	// readability for some anyway gets the longest text the page has instead:
	// on a blog, the sidebar. Explicit markers and the syndication footer are
	// checked first, so a thumbnail above a teaser is still fetched.
	if textLength(html.UnescapeString(plain)) < imagePostMaxCaptionChars && countContentImages(content) > 0 {
		return false
	}

	if textLength(content) < minTextChars {
		// Short content that ends with sentence-final punctuation is likely an
		// intentional short post (quip, aside), not a truncated excerpt.
		// Fetching the page URL for such posts risks replacing real content with
		// readability-extracted boilerplate (sidebars, footers, etc.).
		if endsWithCompleteSentence(plain) {
			return false
		}
		return true
	}
	return false
}

// contactEmailsPerKChar is the address density, in emails per 1000 text
// characters, at which an extraction reads as a contact or staff page rather
// than an article. A directory packs one address every few words; an article
// that merely carries a contact block in its header is thousands of characters
// of prose around a handful of addresses, two orders of magnitude below this.
const contactEmailsPerKChar = 5

// contactMinEmails is the floor below which density is not consulted at all:
// one or two addresses is ordinary in article prose (a correction address, a
// tip line) regardless of how short the piece is.
const contactMinEmails = 3

// looksLikeContactPage returns true when readability-extracted content appears
// to be a sidebar or contact page rather than article prose. The signal is
// email address *density*, not a raw count: a count alone cannot tell a staff
// directory from an article that readability prefixed with the site's contact
// block, and rejecting the latter costs the article its entire body -- the
// feed's teaser is all it will ever have, because full_text_fetched is set
// once whatever the outcome. Obfuscated addresses ("user at domain dot com")
// count the same as plain ones.
func looksLikeContactPage(content string) bool {
	plain := stripTags(content)
	const maxCount = 100 // enough to establish density; bounds the scan
	emails := len(emailRe.FindAllString(plain, maxCount))
	if emails < contactMinEmails {
		return false
	}
	chars := textLength(plain)
	if chars == 0 {
		return true
	}
	return emails*1000 >= contactEmailsPerKChar*chars
}

// endsWithCompleteSentence reports whether s ends with terminal punctuation
// that suggests a complete rather than truncated sentence.
func endsWithCompleteSentence(s string) bool {
	if s == "" {
		return false
	}
	for _, suffix := range []string{".", "!", "?", `"`, "'", "\u2019", "\u201d"} {
		if strings.HasSuffix(s, suffix) {
			return true
		}
	}
	return false
}

// isLinkPost reports whether short content looks like an intentional link-blog
// post rather than a truncated excerpt.
func isLinkPost(content, articleURL string) bool {
	return extractLinkPostURL(content, articleURL) != ""
}

// extractLinkPostURL returns the first outbound URL from a short link-blog
// post. The heuristic: text is very short (<= 200 chars after stripping tags)
// AND the content contains at least one <a href> pointing to a different host
// than the article's own URL. Returns "" if not a link post.
func extractLinkPostURL(content, articleURL string) string {
	if textLength(content) > 200 {
		return ""
	}
	articleHost := ""
	if u, err := url.Parse(articleURL); err == nil {
		articleHost = u.Host
	}
	// Walk href="..." occurrences with simple string scanning.
	lower := strings.ToLower(content)
	for {
		i := strings.Index(lower, `href="`)
		if i < 0 {
			break
		}
		rest := lower[i+6:]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			break
		}
		href := rest[:end]
		lower = rest[end:]
		if strings.HasPrefix(href, "http") {
			if imageURLRe.MatchString(href) {
				continue
			}
			if u, err := url.Parse(href); err == nil && u.Host != articleHost {
				return href
			}
		}
	}
	return ""
}

// feedContentOverlaps checks whether readability-extracted text is about the
// same subject as the original feed content. It extracts 3-word sequences from
// the feed content and checks whether at least one appears in the extracted
// text. When there is zero overlap, the extraction likely captured a sidebar
// or other unrelated page region rather than the article body.
//
// The syndication footer is left out of the comparison. It repeats the post
// title, and the title shows up all over a page -- in a comment that quotes
// it, a related-posts box, a "N thoughts on" heading -- so a match on it says
// nothing about whether the extraction is the body.
//
// When the feed has too little text to form a phrase, its images stand in:
// a post that is only a screenshot has no words to match, and readability's
// retry pass then hands back the page's longest text, which on a blog is the
// sidebar. The extraction must carry at least one of the feed's images. With
// neither text nor images there is nothing to judge, and replacement is
// allowed.
func feedContentOverlaps(feedContent, extracted string) bool {
	feedPlain := strings.ToLower(stripSyndicationFooter(strings.TrimSpace(stripTags(feedContent))))
	words := strings.Fields(feedPlain)
	if len(words) < 3 {
		feedImages := contentImageSrcs(feedContent)
		if len(feedImages) == 0 {
			return true // Not enough feed content to judge
		}
		for src := range contentImageSrcs(extracted) {
			if feedImages[src] {
				return true
			}
		}
		return false
	}

	extractedPlain := strings.ToLower(stripTags(extracted))

	for i := 0; i <= len(words)-3; i++ {
		phrase := words[i] + " " + words[i+1] + " " + words[i+2]
		if strings.Contains(extractedPlain, phrase) {
			return true
		}
	}
	return false
}

// gainsImages reports whether an extraction is worth taking for its images
// though it adds little text: a one-line post around a screenshot or two,
// whose feed item is a teaser with a placeholder thumbnail. The extraction
// must bring more real images than the feed has and keep at least half the
// teaser's text, so a stray image block that drops the prose does not qualify.
// The overlap check still runs afterwards.
func gainsImages(feedContent, extracted string) bool {
	if countContentImages(extracted) <= countContentImages(feedContent) {
		return false
	}
	teaser := textLength(stripSyndicationFooter(strings.TrimSpace(stripTags(feedContent))))
	return 2*textLength(extracted) >= teaser
}

// countContentImages counts <img> elements whose src is a fetchable http(s)
// URL. Lazy-load placeholders (a data: URI with the real address in
// data-src) are not counted: the reader sees a blank pixel.
func countContentImages(content string) int {
	n := 0
	walkContentImages(content, func(string) { n++ })
	return n
}

// contentImageSrcs returns the set of fetchable image URLs in content, by the
// same rule countContentImages counts them.
func contentImageSrcs(content string) map[string]bool {
	srcs := map[string]bool{}
	walkContentImages(content, func(src string) { srcs[src] = true })
	return srcs
}

// walkContentImages calls fn with the src of every <img> whose src is an
// http(s) URL.
func walkContentImages(content string, fn func(src string)) {
	doc, err := html.Parse(strings.NewReader(content))
	if err != nil {
		return
	}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "img" {
			for _, a := range node.Attr {
				if a.Key == "src" {
					src := strings.TrimSpace(a.Val)
					lower := strings.ToLower(src)
					if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
						fn(src)
					}
					break
				}
			}
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
}

// textLength counts non-whitespace characters outside of HTML tags.
// It is intentionally simple and fast — good enough for truncation detection.
func textLength(s string) int {
	inTag := false
	n := 0
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag && r != ' ' && r != '\t' && r != '\n' && r != '\r':
			n++
		}
	}
	return n
}

// stripTags removes HTML tags, returning only the text content.
func stripTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// fetchReadableContent fetches articleURL and runs go-readability to extract
// the main article body as sanitized HTML. The caller's http.Client is used
// so tests can inject a mock transport.
func fetchReadableContent(ctx context.Context, client *http.Client, articleURL string) (string, error) {
	parsedURL, err := url.Parse(articleURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL %q: %w", articleURL, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, articleURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", PageUserAgent)

	httpClient := client
	if httpClient == nil {
		httpClient = newSafeClient(20 * time.Second)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, articleURL)
	}

	// Reject non-HTML responses (images, PDFs, etc.) that readability
	// cannot parse and would produce garbled output.
	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(ct, "text/html") && !strings.HasPrefix(ct, "application/xhtml") {
		return "", fmt.Errorf("non-HTML content-type %q for %s", ct, articleURL)
	}

	const maxArticleBytes = 10 << 20 // 10 MB cap for full-text extraction.
	// dom.Parse is what readability.FromReader uses, charset detection
	// included; parsing here first lets the comment thread go before
	// readability can score it.
	doc, err := dom.Parse(io.LimitReader(resp.Body, maxArticleBytes))
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", articleURL, err)
	}
	stripCommentSections(doc)
	parser := readability.NewParser()
	article, err := parser.ParseAndMutate(doc, parsedURL)
	if err != nil {
		return "", fmt.Errorf("readability parse: %w", err)
	}
	if article.Node == nil {
		return "", fmt.Errorf("readability returned no content for %s", articleURL)
	}

	var buf bytes.Buffer
	if err := article.RenderHTML(&buf); err != nil {
		return "", fmt.Errorf("readability render: %w", err)
	}
	if buf.Len() == 0 {
		return "", fmt.Errorf("readability rendered empty content for %s", articleURL)
	}
	return trimSurroundingBoilerplate(buf.String()), nil
}

// commentSectionIDs and commentSectionClasses name the containers that
// WordPress themes, wpDiscuz, Jetpack, and Disqus put reader comments and the
// reply form in. Matching is exact -- an id, or one whole class token -- so a
// class that merely contains the word ("commentary", "no-comments-yet") is
// left alone.
var (
	commentSectionIDs = map[string]bool{
		"comments": true, "respond": true, "wpdcom": true,
		"disqus_thread": true, "comment-section": true, "commentform": true,
	}
	commentSectionClasses = map[string]bool{
		"comments-area": true, "comment-list": true, "commentlist": true,
		"comment-respond": true, "wpd-thread-list": true, "wpdiscuz-comment-area": true,
	}
)

// stripCommentSections removes reader-comment containers from a parsed page
// before readability scores it.
//
// Readability already discounts comment-looking nodes, but only on its first
// pass. When that pass yields under 500 characters -- a one-line post around
// a couple of images -- it retries with the filter off, and a thread of ninety
// comments then outscores the post on text alone. The extraction becomes the
// thread, and the phrase-overlap check can be satisfied by any commenter who
// quotes the title. Removing the thread up front leaves the retry nothing to
// fall back to.
//
// The page's structural elements are never removed, even if a theme hangs a
// comment id on one: losing the article to a misnamed wrapper is worse than
// keeping a thread.
func stripCommentSections(doc *html.Node) {
	var doomed []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && isCommentSection(n) {
			doomed = append(doomed, n)
			return // everything inside goes with it
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	for _, n := range doomed {
		n.Parent.RemoveChild(n)
	}
}

func isCommentSection(n *html.Node) bool {
	switch n.Data {
	case "html", "head", "body", "main", "article":
		return false
	}
	for _, a := range n.Attr {
		switch a.Key {
		case "id":
			if commentSectionIDs[strings.ToLower(a.Val)] {
				return true
			}
		case "class":
			for _, c := range strings.Fields(strings.ToLower(a.Val)) {
				if commentSectionClasses[c] {
					return true
				}
			}
		}
	}
	return false
}

// Tags that group other blocks. Only these are candidates for trimming: a
// readability extraction of an ordinary article puts its paragraphs directly
// under the page wrapper, and a short opening or closing paragraph is prose,
// not boilerplate. Restricting the trim to containers means the common case
// passes through untouched and only page furniture -- a sidebar cell, a
// navigation div -- can be dropped.
var boilerplateContainerTags = map[string]bool{
	"div": true, "td": true, "tr": true, "table": true, "tbody": true,
	"aside": true, "nav": true, "section": true, "header": true,
	"footer": true, "ul": true, "ol": true, "center": true, "form": true,
}

// Tags that hold a single run of prose. The longest of these inside a
// container is what separates an article from a menu: page furniture is many
// short lines, an article is at least one long one.
var proseTags = map[string]bool{
	"p": true, "li": true, "blockquote": true, "pre": true, "dd": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
}

// What a menu looks like, and every bound here is drawn from what the repair
// pass proposed to delete when the rule was looser. A menu is several short
// labels; the content that kept getting caught was one long line, or two
// lines, or lines that finish a sentence.
const (
	// menuMaxLineChars is the length at which a line stops being a label and
	// starts being a sentence. Clayton Cramer's entire post -- one 128
	// character line ending in "blogger app" -- sat above this and was still
	// being deleted by a rule that only looked at paragraph counts.
	menuMaxLineChars = 60
	// menuMinLines is how many labels it takes to be a list of them. Two short
	// lines are as likely to be a pair of adventure hooks as a nav bar.
	menuMinLines = 3
	// menuMaxChars bounds the whole block: past this it is a body of clipped
	// lines (verse, a transcript, a list post), not furniture.
	menuMaxChars = 400
)

// trimSurroundingBoilerplate drops page furniture that readability pulled in
// on either side of the article body. Sites that still lay out with tables --
// acecomments.mu.nu is the case that prompted this -- hand readability the
// whole row, so the extraction is the contact sidebar, then the article, then
// the navigation menu. The contact block passing the density test is correct
// (the extraction *is* mostly article), which is exactly why the addresses
// then rode into the stored body and out to the reader.
//
// Only leading and trailing sibling containers are removed, and only when
// something between them reads as prose; the article's own paragraphs are
// never candidates. Anything unparseable, unwrapped, or prose-free comes back
// untouched, leaving the contact-page and too-short checks to decide.
func trimSurroundingBoilerplate(content string) string {
	trimmed, _ := trimSurroundingBoilerplateDetail(content)
	return trimmed
}

// trimSurroundingBoilerplateDetail is trimSurroundingBoilerplate with a record
// of what it dropped: the text of each removed block, in document order. A
// repair pass rewrites bodies in place with no way back, so an operator has to
// be able to see what a run would remove before running it.
func trimSurroundingBoilerplateDetail(content string) (string, []string) {
	doc, err := html.Parse(strings.NewReader(content))
	if err != nil {
		return content, nil
	}
	body := findNode(doc, "body")
	if body == nil {
		return content, nil
	}

	// Descend past wrappers that hold a single container -- readability's own
	// page div, and whatever the site wrapped the layout in -- to the level
	// where the siblings are the article and the furniture around it.
	container := body
	for {
		kids := elementChildren(container)
		if len(kids) != 1 || !boilerplateContainerTags[kids[0].Data] {
			break
		}
		container = kids[0]
	}

	blocks := elementChildren(container)
	if len(blocks) < 2 {
		return content, nil
	}

	first, last := -1, -1
	for i, b := range blocks {
		if !isBoilerplateBlock(b) {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 || (first == 0 && last == len(blocks)-1) {
		return content, nil // nothing to keep, or nothing to drop
	}

	var removed []string
	for i, b := range blocks {
		if i < first || i > last {
			removed = append(removed, strings.Join(strings.Fields(nodeText(b)), " "))
			container.RemoveChild(b)
		}
	}

	var buf bytes.Buffer
	for c := body.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&buf, c); err != nil {
			return content, nil
		}
	}
	return buf.String(), removed
}

// isBoilerplateBlock reports whether a sibling container is page furniture
// rather than part of the article: empty, address-dense, or a run of short
// lines that never finishes a sentence.
func isBoilerplateBlock(n *html.Node) bool {
	if !boilerplateContainerTags[n.Data] {
		return false
	}
	text := nodeText(n)
	if textLength(text) == 0 {
		return true
	}
	if looksLikeContactPage(text) {
		return true
	}
	return looksLikeMenu(n)
}

// looksLikeMenu reports whether a block is a list of navigation labels.
//
// The test is deliberately narrow, because the loose version of it was
// expensive. Judged by "no long paragraph and not much text", it proposed
// deleting numbered footnotes, a list post, a reading list, a pull quote with
// its attribution, a one-line post, and the tweets that close an article --
// all short-lined, because that is how those forms work. A menu is narrower
// than that: several labels, each too short to be a sentence, none of which
// finishes one.
func looksLikeMenu(n *html.Node) bool {
	lines := lineChunks(n)
	if len(lines) < menuMinLines {
		return false
	}
	total := 0
	for _, line := range lines {
		length := textLength(line)
		if length >= menuMaxLineChars {
			return false
		}
		if endsWithCompleteSentence(strings.TrimSpace(line)) {
			return false
		}
		total += length
	}
	return total < menuMaxChars
}

// lineChunks returns the block's text one line-level element at a time, or the
// whole text as a single chunk when it has no line-level elements to divide it.
func lineChunks(n *html.Node) []string {
	var lines []string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && proseTags[c.Data] {
				lines = append(lines, nodeText(c))
				continue // nested prose belongs to this line, not beside it
			}
			walk(c)
		}
	}
	walk(n)
	if len(lines) == 0 {
		return []string{nodeText(n)}
	}
	return lines
}

// nodeText joins every text node under n with spaces, so that words separated
// only by markup (<br/>, a <span> around a name) do not run together.
func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.TextNode {
				b.WriteString(c.Data)
				b.WriteByte(' ')
			}
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// elementChildren returns n's direct children that are elements.
func elementChildren(n *html.Node) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			out = append(out, c)
		}
	}
	return out
}

// findNode returns the first element with the given tag name, or nil.
func findNode(n *html.Node, tag string) *html.Node {
	if n.Type == html.ElementNode && n.Data == tag {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findNode(c, tag); found != nil {
			return found
		}
	}
	return nil
}
