package jobs

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func assertRepoChoicesIgnoreFilters(t *testing.T, store Store) {
	t.Helper()
	prefix := "repo-filter-" + newID()
	first, second := prefix+"-a", prefix+"-b"
	for _, j := range []Job{
		{Repo: first, Ref: "main", Status: StatusSucceeded},
		{Repo: second, Ref: "feature", Status: StatusRejected, RejectKind: RejectKindBranchGating},
	} {
		if _, err := store.Create(t.Context(), j); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []SummaryQuery{
		{Repo: first},
		{Repo: second},
		{Repo: first, Ref: "main", Statuses: []Status{StatusFailed}},
		{Repo: first, Ref: "no-matching-branch"},
	} {
		counts, err := store.SummaryCounts(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(counts.Repos, first) || !slices.Contains(counts.Repos, second) {
			t.Fatalf("query %+v narrowed repo choices: %v", q, counts.Repos)
		}
		if q.Ref == "no-matching-branch" && (counts.All != 0 || counts.Matching != 0) {
			t.Fatalf("counts no longer respect filters: %+v", counts)
		}
	}
}

func TestMemoryRepoChoicesIgnoreFilters(t *testing.T) {
	assertRepoChoicesIgnoreFilters(t, NewMemoryStore())
}

func TestPostgresRepoChoicesIgnoreFilters(t *testing.T) {
	store := openLiveStore(t)
	// Use a temporary database in verification; remove only
	// records created by this test when run against an existing database.
	before, err := store.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, j := range before {
		known[j.ID] = true
	}
	t.Cleanup(func() {
		// Cleanup needs its own context after the test context is cancelled.
		ctx := context.Background()
		after, err := store.List(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		for _, j := range after {
			if !known[j.ID] && strings.HasPrefix(j.Repo, "repo-filter-") {
				if _, err := store.db.ExecContext(ctx, "DELETE FROM jobs WHERE id = $1", j.ID); err != nil {
					t.Error(err)
				}
			}
		}
	})
	assertRepoChoicesIgnoreFilters(t, store)
}
