//go:build brain_harness

package cli

import (
	"fmt"
	"sort"
	"strings"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// Memories are partitioned by branch, and a branch's partition is a fork-time
// copy — so which branch a retrieval reads is not a detail, it is the corpus.
// On entire-brain today that is 41,155 records across 115 branch values, of
// which main holds 39,210: measuring against the union instead of against one
// branch is measuring a corpus no agent ever sees.
//
// The eval harness took a branch per task and keyed a cache by it, but filled
// every key with the same unfiltered factstore.Load, so --branch and a task's
// branch field were both inert. Every arm, every label set and every number
// produced since has been scored against the union.
//
// Two rules here, and the second is the one that matters:
//
//   - An empty branch means "do not narrow", because a run that never asked
//     for a branch should not be silently re-pointed at one.
//   - A branch that exists in the request but holds no memories is an ERROR,
//     not an empty corpus. This is the failure this file exists to stop: a
//     mistyped or fork-time-absent branch silently scores 0.0 across the
//     board, which reads as a retrieval regression rather than as a typo.
//     recall has exactly this trap and it has already cost a review cycle;
//     the harness refuses instead, and names the branches that do exist.

// evalFactsForBranch narrows a loaded corpus to one branch's partition.
func evalFactsForBranch(facts []factRecord, branch string) ([]factRecord, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return facts, nil
	}
	out := make([]factRecord, 0, len(facts))
	for _, f := range facts {
		if f.Branch == branch {
			out = append(out, f)
		}
	}
	// An empty result is only a mistake when there was something to miss. A
	// store with no memories at all is a legitimate state — the history and
	// raw-session retrievers do not read memories, and a brain can be indexed
	// before it is ever distilled — so refusing there would turn a valid run
	// into an error. Refuse only when the corpus HAS memories and none of
	// them are on the requested branch, which is the typo case.
	if len(out) == 0 && len(facts) > 0 {
		return nil, fmt.Errorf(
			"no memories are stored on branch %q, so every task would score against an empty corpus; branches present: %s",
			branch, strings.Join(evalBranchesPresent(facts, 12), ", "))
	}
	return out, nil
}

// evalBranchesPresent lists the branches a corpus actually holds, largest
// first, so the error above points at the likely intended spelling rather
// than at an alphabetical accident.
func evalBranchesPresent(facts []factRecord, limit int) []string {
	counts := map[string]int{}
	for _, f := range facts {
		if b := strings.TrimSpace(f.Branch); b != "" {
			counts[b]++
		}
	}
	if len(counts) == 0 {
		return []string{"(none)"}
	}
	names := make([]string, 0, len(counts))
	for b := range counts {
		names = append(names, b)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	if limit > 0 && len(names) > limit {
		names = append(names[:limit:limit], fmt.Sprintf("and %d more", len(counts)-limit))
	}
	return names
}

// evalCorpusLoader resolves a branch to the memories an eval task should
// score against. It exists as a type so the whole resolution — load the store
// once, narrow per branch, cache the result — is one seam a test can drive
// against a real store, rather than inline logic in a long run loop that no
// test reaches. The original defect was exactly that: the call site cached
// per branch but filled every key with the same unfiltered load, and nothing
// could see it.
type evalCorpusLoader struct {
	brainDir string
	all      []factRecord
	loaded   bool
	byBranch map[string][]factRecord
	// loads counts reads of the store. Loading once per run rather than once
	// per branch is the other half of the original defect's cost, and a count
	// is the only way a test can see it: every load returns the same records,
	// so re-reading is invisible in the result.
	loads int
}

// forBranch returns the branch's memories, loading the store at most once per
// run and narrowing at most once per branch.
func (l *evalCorpusLoader) forBranch(branch string) ([]factRecord, error) {
	if l.byBranch == nil {
		l.byBranch = map[string][]factRecord{}
	}
	if facts, ok := l.byBranch[branch]; ok {
		return facts, nil
	}
	if !l.loaded {
		loaded, err := factstore.Load(l.brainDir)
		if err != nil {
			return nil, err
		}
		l.all = loaded
		l.loaded = true
		l.loads++
	}
	facts, err := evalFactsForBranch(l.all, branch)
	if err != nil {
		return nil, err
	}
	l.byBranch[branch] = facts
	return facts, nil
}
