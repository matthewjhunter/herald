package storage

import (
	"database/sql"
	"testing"
)

// TestMigration0025 covers the cleanup of summaries that only say there was
// nothing to summarize: each becomes a skip marker and stays the current row
// even over earlier text, which for a body with no article in it was made up;
// real summaries are left alone.
func TestMigration0025(t *testing.T) {
	dsn, drop := testDSN(t)
	defer drop()

	s, err := NewStore(dsn)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	only := historyArticle(t, s, "only")       // one row, a nothing-to-summarize reply
	earlier := historyArticle(t, s, "earlier") // older text, then a reply on top of it
	both := historyArticle(t, s, "both")       // two replies
	realOne := historyArticle(t, s, "real")    // a real summary that mentions "the provided text"
	s.Close()

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	migrateDownTo(t, db, 24)

	const reply = "The provided text contains no substantive article content to summarize. It consists only of a disclaimer."
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	ins := `INSERT INTO article_summaries (article_id, ai_summary, model, is_current, generated_at) VALUES ($1, $2, $3, $4, now() - $5 * INTERVAL '1 hour')`
	exec(ins, only, reply, "local-model", true, 1)
	exec(ins, earlier, "A summary an older model invented from the title.", "old-model", false, 2)
	exec(ins, earlier, reply, "local-model", true, 1)
	exec(ins, both, "There is no article content to summarize.", "cloud-model", false, 2)
	exec(ins, both, reply, "local-model", true, 1)
	exec(ins, realOne, "The provided text contains excerpts from a prayer, with a short reflection.", "local-model", true, 1)

	s, err = NewStore(dsn)
	if err != nil {
		t.Fatalf("NewStore after seeding: %v", err)
	}
	defer s.Close()

	current := func(id int64) *ArticleSummary {
		t.Helper()
		got, err := s.GetArticleSummary(id)
		if err != nil {
			t.Fatalf("GetArticleSummary(%d): %v", id, err)
		}
		if got == nil {
			t.Fatalf("article %d has no current summary row", id)
		}
		return got
	}

	if got := current(only); got.AISummary != "" || got.SkipReason == "" || got.Model != "local-model" {
		t.Errorf("only: current = text %q reason %q model %q, want a skip marker from local-model", got.AISummary, got.SkipReason, got.Model)
	}
	if got := current(earlier); got.AISummary != "" || got.Model != "local-model" {
		t.Errorf("earlier: current = text %q by %q, want the skip marker to stay current", got.AISummary, got.Model)
	}
	if got := current(both); got.AISummary != "" || got.Model != "local-model" {
		t.Errorf("both: current = text %q model %q, want the newest skip marker", got.AISummary, got.Model)
	}
	if got := current(realOne); got.AISummary == "" {
		t.Errorf("real: a real summary was turned into a skip marker (%q)", got.SkipReason)
	}

	// Still exactly one current row per article, and no reply text left.
	var multi, left int
	if err := db.QueryRow(`SELECT count(*) FROM (SELECT article_id FROM article_summaries WHERE is_current GROUP BY 1 HAVING count(*) <> 1) x`).Scan(&multi); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM article_summaries WHERE ai_summary ILIKE '%to summarize%'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if multi != 0 || left != 0 {
		t.Errorf("articles without exactly one current row: %d; reply text left: %d", multi, left)
	}
}
