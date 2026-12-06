//go:build brain_harness

package cli

import (
	"strings"
	"testing"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

func branchFact(id, branch, text string) factRecord {
	return factRecord{ID: id, Branch: branch, Text: text, Status: factStatusActive}
}

func branchCorpus() []factRecord {
	return []factRecord{
		branchFact("fact:m1", "main", "main memory one"),
		branchFact("fact:m2", "main", "main memory two"),
		branchFact("fact:m3", "main", "main memory three"),
		branchFact("fact:f1", "feat/retrieval", "feature memory one"),
		branchFact("fact:f2", "feat/retrieval", "feature memory two"),
		branchFact("fact:o1", "eval-xl", "other memory"),
	}
}

// The whole point: a branch gets its own partition, not the union.
func TestEvalFactsForBranchNarrows(t *testing.T) {
	t.Parallel()
	all := branchCorpus()

	got, err := evalFactsForBranch(all, "feat/retrieval")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 memories on feat/retrieval, got %d", len(got))
	}
	for _, f := range got {
		if f.Branch != "feat/retrieval" {
			t.Fatalf("leaked a %s memory into the feat/retrieval corpus: %s", f.Branch, f.ID)
		}
	}
	if len(got) == len(all) {
		t.Fatalf("filter returned the whole corpus; --branch is still inert")
	}
}

// Two branches must not resolve to the same corpus.
func TestEvalFactsForBranchDistinguishesBranches(t *testing.T) {
	t.Parallel()
	all := branchCorpus()

	main, err := evalFactsForBranch(all, "main")
	if err != nil {
		t.Fatalf("main: %v", err)
	}
	feat, err := evalFactsForBranch(all, "feat/retrieval")
	if err != nil {
		t.Fatalf("feat: %v", err)
	}
	if len(main) == len(feat) {
		t.Fatalf("main and feat/retrieval resolved to the same size (%d); the branch is being ignored", len(main))
	}
	seen := map[string]bool{}
	for _, f := range main {
		seen[f.ID] = true
	}
	for _, f := range feat {
		if seen[f.ID] {
			t.Fatalf("memory %s appears in both branch corpora", f.ID)
		}
	}
}

// A run that never asked for a branch must not be silently re-pointed at one.
func TestEvalFactsForBranchEmptyMeansNoNarrowing(t *testing.T) {
	t.Parallel()
	all := branchCorpus()
	for _, in := range []string{"", "   "} {
		got, err := evalFactsForBranch(all, in)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", in, err)
		}
		if len(got) != len(all) {
			t.Fatalf("%q narrowed the corpus to %d of %d", in, len(got), len(all))
		}
	}
}

// The failure this file exists to stop: a branch with no memories must be an
// error, never an empty corpus that scores 0.0 and reads as a regression.
func TestEvalFactsForBranchRefusesEmptyPartition(t *testing.T) {
	t.Parallel()
	all := branchCorpus()

	got, err := evalFactsForBranch(all, "feat/retreival") // transposed letters
	if err == nil {
		t.Fatalf("a branch with no memories returned %d memories instead of an error", len(got))
	}
	if got != nil {
		t.Fatalf("expected no corpus alongside the error, got %d memories", len(got))
	}
	msg := err.Error()
	for _, want := range []string{"feat/retreival", "empty corpus", "main"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error should name %q so the typo is findable; got: %s", want, msg)
		}
	}
}

// The suggestion list is only useful if the likeliest branch leads.
func TestEvalBranchesPresentOrderedByPopulation(t *testing.T) {
	t.Parallel()
	got := evalBranchesPresent(branchCorpus(), 0)
	if len(got) < 3 {
		t.Fatalf("expected three branches, got %v", got)
	}
	if got[0] != "main" {
		t.Fatalf("largest branch should lead, got %v", got)
	}
	if got[1] != "feat/retrieval" {
		t.Fatalf("second-largest branch should follow, got %v", got)
	}
}

// A store with 115 branch values must not paste all of them into an error.
func TestEvalBranchesPresentCapsTheList(t *testing.T) {
	t.Parallel()
	facts := []factRecord{}
	for i := 0; i < 40; i++ {
		facts = append(facts, branchFact("fact:a", string(rune('a'+i%26))+"-branch-"+strings.Repeat("x", i%3), "text"))
	}
	got := evalBranchesPresent(facts, 5)
	if len(got) != 6 {
		t.Fatalf("expected 5 branches plus an overflow note, got %d: %v", len(got), got)
	}
	if !strings.HasPrefix(got[len(got)-1], "and ") {
		t.Fatalf("expected an overflow note last, got %v", got)
	}
}

// A corpus whose records carry no branch at all must not claim branches exist.
func TestEvalBranchesPresentHandlesBranchlessCorpus(t *testing.T) {
	t.Parallel()
	got := evalBranchesPresent([]factRecord{{ID: "fact:x", Text: "t"}}, 5)
	if len(got) != 1 || got[0] != "(none)" {
		t.Fatalf("expected (none) for a branchless corpus, got %v", got)
	}
}

// The loader is driven against a REAL store, because the original defect was
// not in the narrowing rule — it was in the call site's load, which cached
// per branch and filled every key with the same unfiltered read. A test of
// the filter alone would still pass against that bug.
func TestEvalCorpusLoaderNarrowsAgainstARealStore(t *testing.T) {
	brainDir := t.TempDir()
	if err := factstore.Write(brainDir, []factRecord{
		branchFact("fact:m1", "main", "main memory one"),
		branchFact("fact:m2", "main", "main memory two"),
		branchFact("fact:m3", "main", "main memory three"),
		branchFact("fact:f1", "feat/retrieval", "feature memory one"),
	}); err != nil {
		t.Fatalf("seed store: %v", err)
	}

	loader := &evalCorpusLoader{brainDir: brainDir}

	main, err := loader.forBranch("main")
	if err != nil {
		t.Fatalf("main: %v", err)
	}
	feat, err := loader.forBranch("feat/retrieval")
	if err != nil {
		t.Fatalf("feat: %v", err)
	}

	if len(main) != 3 {
		t.Fatalf("expected 3 memories on main, got %d", len(main))
	}
	if len(feat) != 1 {
		t.Fatalf("expected 1 memory on feat/retrieval, got %d", len(feat))
	}
	if len(main) == len(feat) {
		t.Fatalf("both branches resolved to the same corpus; the load is still unfiltered")
	}
	for _, f := range feat {
		if f.Branch != "feat/retrieval" {
			t.Fatalf("loader leaked a %s memory into feat/retrieval", f.Branch)
		}
	}
}

// A second call for the same branch must come from the cache, and the cache
// must be keyed by branch rather than shared.
func TestEvalCorpusLoaderCachesPerBranch(t *testing.T) {
	brainDir := t.TempDir()
	if err := factstore.Write(brainDir, []factRecord{
		branchFact("fact:m1", "main", "main memory"),
		branchFact("fact:f1", "feat/retrieval", "feature memory"),
	}); err != nil {
		t.Fatalf("seed store: %v", err)
	}
	loader := &evalCorpusLoader{brainDir: brainDir}

	first, err := loader.forBranch("main")
	if err != nil {
		t.Fatalf("main: %v", err)
	}
	feat, err := loader.forBranch("feat/retrieval")
	if err != nil {
		t.Fatalf("feat: %v", err)
	}
	if len(feat) != 1 || feat[0].Branch != "feat/retrieval" {
		t.Fatalf("cache is not keyed by branch; feat/retrieval got %+v", feat)
	}
	second, err := loader.forBranch("main")
	if err != nil {
		t.Fatalf("main again: %v", err)
	}
	if len(second) != len(first) {
		t.Fatalf("cached main corpus changed after another branch was resolved: %d then %d", len(first), len(second))
	}
	if len(second) != 1 || second[0].Branch != "main" {
		t.Fatalf("cache returned the wrong branch's memories: %+v", second)
	}
	if loader.loads != 1 {
		t.Fatalf("store should be read once per run, not once per branch: %d reads", loader.loads)
	}
}

// An absent branch must fail the run rather than hand back an empty corpus.
func TestEvalCorpusLoaderRefusesAbsentBranch(t *testing.T) {
	brainDir := t.TempDir()
	if err := factstore.Write(brainDir, []factRecord{
		branchFact("fact:m1", "main", "main memory"),
	}); err != nil {
		t.Fatalf("seed store: %v", err)
	}
	loader := &evalCorpusLoader{brainDir: brainDir}

	got, err := loader.forBranch("feat/typo")
	if err == nil {
		t.Fatalf("absent branch returned %d memories instead of an error", len(got))
	}
	if !strings.Contains(err.Error(), "main") {
		t.Fatalf("error should name the branches that exist; got: %s", err)
	}
}

// A store with no memories at all is a legitimate state: the history and
// raw-session retrievers do not read memories, and a brain can be indexed
// before it is ever distilled. Narrowing must not turn that into an error.
// This is the case that broke TestRunFactsEvalBranchScopesHistoryAndQuery on
// every platform when the refusal was written unconditionally.
func TestEvalFactsForBranchAllowsAnEmptyStore(t *testing.T) {
	t.Parallel()
	got, err := evalFactsForBranch(nil, "main")
	if err != nil {
		t.Fatalf("an empty store must not be an error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no memories, got %d", len(got))
	}

	got, err = evalFactsForBranch([]factRecord{}, "feature")
	if err != nil {
		t.Fatalf("an empty store must not be an error for any branch: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected no memories, got %d", len(got))
	}
}

// ...but a store that HAS memories and none on the branch is still refused.
func TestEvalFactsForBranchStillRefusesWhenOtherBranchesExist(t *testing.T) {
	t.Parallel()
	if _, err := evalFactsForBranch(branchCorpus(), "feat/typo"); err == nil {
		t.Fatalf("a populated store with nothing on the branch must still refuse")
	}
}
