package cli

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

// None of these use t.Parallel: the memo is process-global state.

func memoFact(id, text string, paths ...string) factRecord {
	return factRecord{ID: id, Text: text, Status: factStatusActive, Paths: paths}
}

// The memo must never change what tokenization produces. Covers the shapes
// the tokenizer treats differently: plain words, camelCase (which the history
// normalizer splits), taxonomy dots, CJK (bigram-expanded), and empty.
func TestFactSearchTokensMemoMatchesUncached(t *testing.T) {
	resetFactTokenMemo()
	cases := []factRecord{
		memoFact("fact:a", "the brain stores durable memories"),
		memoFact("fact:b", "MySQLConnection pooling in entireDB"),
		memoFact("fact:c", "decision recorded", "architecture.sync.auth", "workflow.release.gate"),
		memoFact("fact:d", "東京都のデータベース設計"),
		memoFact("fact:e", ""),
		memoFact("fact:f", "mixed 東京 and ascii", "constraints.cjk.note"),
	}
	for _, f := range cases {
		want := tokenizeFactHaystack(factHaystack(f))
		// twice: once cold, once served from the memo
		for _, pass := range []string{"cold", "warm"} {
			got := factSearchTokens(f)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s pass %s: tokens diverged from the uncached tokenizer\n got %q\nwant %q",
					f.ID, pass, got, want)
			}
		}
	}
}

// The key is content, not identity. A memory rewritten in place keeps its id,
// so an id-keyed cache would serve the old tokens forever; this asserts the
// new text wins.
func TestFactSearchTokensMemoKeyedOnContent(t *testing.T) {
	resetFactTokenMemo()
	before := memoFact("fact:same", "we deploy on thursdays")
	after := memoFact("fact:same", "we deploy on mondays")

	got := factSearchTokens(before)
	if !hasMemoToken(got, "thursdays") {
		t.Fatalf("setup: expected thursdays in %q", got)
	}
	got = factSearchTokens(after)
	if hasMemoToken(got, "thursdays") {
		t.Fatalf("rewritten memory served stale tokens: %q", got)
	}
	if !hasMemoToken(got, "mondays") {
		t.Fatalf("rewritten memory lost its new tokens: %q", got)
	}
}

// Paths are part of the tokenized input, so they must be part of the key.
func TestFactSearchTokensMemoKeyedOnPaths(t *testing.T) {
	resetFactTokenMemo()
	a := memoFact("fact:p1", "same text", "architecture.sync.auth")
	b := memoFact("fact:p2", "same text", "workflow.release.gate")

	ta := factSearchTokens(a)
	tb := factSearchTokens(b)
	if hasMemoToken(tb, "auth") {
		t.Fatalf("paths ignored in the key: %q leaked into %q", ta, tb)
	}
	if !hasMemoToken(tb, "release") {
		t.Fatalf("second memory lost its own path tokens: %q", tb)
	}
}

// Two distinct memories with identical text and paths tokenize identically by
// definition, so they share one entry. That sharing is the saving.
func TestFactSearchTokensMemoSharesIdenticalContent(t *testing.T) {
	resetFactTokenMemo()
	a := memoFact("fact:x", "duplicate memory text", "project.a.note")
	b := memoFact("fact:y", "duplicate memory text", "project.a.note")

	ta := factSearchTokens(a)
	tb := factSearchTokens(b)
	if !reflect.DeepEqual(ta, tb) {
		t.Fatalf("identical content tokenized differently:\n%q\n%q", ta, tb)
	}
	if n := factTokenMemoLen(); n != 1 {
		t.Fatalf("identical content should occupy one entry, got %d", n)
	}
}

// The memo is bounded. A process that ranks more distinct texts than the cap
// must not grow without limit.
func TestFactSearchTokensMemoBounded(t *testing.T) {
	resetFactTokenMemo()
	for i := 0; i < factTokenMemoMaxEntries+64; i++ {
		factSearchTokens(memoFact(fmt.Sprintf("fact:%d", i), fmt.Sprintf("distinct memory text number %d", i)))
		if n := factTokenMemoLen(); n > factTokenMemoMaxEntries {
			t.Fatalf("memo exceeded its cap: %d > %d", n, factTokenMemoMaxEntries)
		}
	}
	if n := factTokenMemoLen(); n == 0 {
		t.Fatalf("memo emptied itself and stayed empty")
	}
}

// The returned slice is shared with the memo and with every other caller
// holding the same content. Appending to it is therefore not a private act:
// two callers that append to the same memoized slice write to the SAME index
// of the SAME backing array, and the second silently overwrites the first.
// The memo clips the returned capacity so an append is forced to copy.
func TestFactSearchTokensMemoResultIsAppendSafe(t *testing.T) {
	resetFactTokenMemo()
	// The text must be a shape that makes the tokenizer APPEND: the
	// camel-split pass adds pieces past the plain-token slice, which leaves
	// spare capacity for a caller's append to land in. Plain lowercase text
	// tokenizes to a slice with cap == len, where an append always copies and
	// the hazard cannot occur — measured: "alpha beta gamma delta epsilon
	// zeta" has spare 0, this has spare 3.
	f := memoFact("fact:append", "MySQLConnection poolSize retryBackoff forceTLS")

	// Two independent callers, same content, so both hold the same slice.
	a := factSearchTokens(f)
	b := factSearchTokens(f)

	mineA := append(a, "FROM-A")
	mineB := append(b, "FROM-B")

	if last := mineA[len(mineA)-1]; last != "FROM-A" {
		t.Fatalf("caller A's append was overwritten by caller B: got %q, want FROM-A", last)
	}
	if last := mineB[len(mineB)-1]; last != "FROM-B" {
		t.Fatalf("caller B's append did not survive: got %q, want FROM-B", last)
	}

	// And the memo itself still serves the unextended tokens.
	third := factSearchTokens(f)
	if len(third) != len(a) {
		t.Fatalf("memo length changed under a caller's append: %d, want %d", len(third), len(a))
	}
	if hasMemoToken(third, "FROM-A") || hasMemoToken(third, "FROM-B") {
		t.Fatalf("memo served a caller's appended token: %q", third)
	}
}

// Ranking is reachable from concurrent callers (RankFacts is handed out as a
// function value). Run under -race, this asserts the memo is not a data race.
func TestFactSearchTokensMemoConcurrent(t *testing.T) {
	resetFactTokenMemo()
	facts := make([]factRecord, 64)
	for i := range facts {
		facts[i] = memoFact(fmt.Sprintf("fact:c%d", i), fmt.Sprintf("concurrent memory text %d about retrieval", i))
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < 20; r++ {
				for _, f := range facts {
					_ = factSearchTokens(f)
				}
			}
		}()
	}
	wg.Wait()
}

// End to end: the ranked result must be byte-identical whether the memo is
// cold or warm. This is the property the whole change rests on.
func TestFactSearchTokensMemoLeavesRankingUnchanged(t *testing.T) {
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	facts := []factRecord{
		memoFact("fact:r1", "BM25 replaced the flat term overlap scorer", "architecture.retrieval.decision"),
		memoFact("fact:r2", "the embedder was removed after the eval", "architecture.retrieval.decision"),
		memoFact("fact:r3", "deploy gates run on the release branch", "workflow.release.gate"),
		memoFact("fact:r4", "MySQLConnection pooling notes", "architecture.storage.note"),
	}
	for i := range facts {
		facts[i].UpdatedAt = now.Add(-time.Duration(i) * time.Hour)
	}
	const query = "retrieval scorer decision"

	resetFactTokenMemo()
	cold := rankFactsAt(facts, query, 10, false, now)
	warm := rankFactsAt(facts, query, 10, false, now)

	if len(cold) != len(warm) {
		t.Fatalf("cold and warm ranking differ in length: %d vs %d", len(cold), len(warm))
	}
	for i := range cold {
		if cold[i].ID != warm[i].ID {
			t.Fatalf("rank %d differs cold vs warm: %s vs %s", i, cold[i].ID, warm[i].ID)
		}
	}
	if len(cold) == 0 {
		t.Fatalf("fixture matched nothing; the test would pass vacuously")
	}
}

func hasMemoToken(tokens []string, want string) bool {
	for _, t := range tokens {
		if t == want {
			return true
		}
	}
	return false
}
