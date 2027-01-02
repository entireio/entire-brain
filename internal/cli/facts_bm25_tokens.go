package cli

import (
	"strings"
	"sync"
)

// Tokenization is the hot path of fact ranking. newBM25Corpus calls
// factSearchTokens once per candidate, and the corpus is rebuilt on EVERY
// query, so the whole corpus is re-tokenized per query.
//
// Measured on entire-brain main (3,701 active memories), corpus build and the
// tokenization inside it:
//
//	    467 memories    3.1 ms    87.5% tokenization
//	  1,209 memories    9.6 ms    83.5% tokenization
//	  3,701 memories   29.2 ms    77.5% tokenization
//
// Strictly linear: 7.9x the corpus costs 7.9x the time. The note on
// bm25Corpus estimated "well under a millisecond for 1,209 facts" and
// deferred an inverted index until counts grew "by orders of magnitude";
// the real figure at 1,209 is 9.6 ms, so the threshold it was waiting for
// had already been crossed.
//
// Multi-query consumers pay it per query: the eval harness ranks 130 tasks
// across several arms and the outline arm ranks twice, so one run re-tokenizes
// the same corpus hundreds of times.
//
// This memo removes the repeat, and it removes it without an invalidation
// rule to get wrong. factSearchTokens reads a fact's Text and its Paths and
// nothing else — no id, no timestamp, no status — so the concatenated
// haystack IS the whole input, and keying the cache on that haystack makes
// the memo a pure function memo rather than a cache with a staleness window.
// A rewritten fact has a different haystack and therefore cannot be served
// another fact's tokens; two distinct facts with identical text legitimately
// share an entry, because they tokenize identically by definition.

// factTokenMemoMaxEntries bounds the memo. Entries are keyed by content, so
// the live set is bounded by the number of distinct memory texts a process
// ranks — ~3.7k on the largest store here. The cap exists for a process that
// ranks far more than that (a long-lived server across many repos), and is
// set well above any realistic single corpus so no single corpus can thrash
// it. On overflow the memo RESETS rather than evicting one entry: that costs
// one cold rebuild and keeps the policy a single branch, where an LRU would
// add per-lookup bookkeeping to the path this exists to make cheaper.
const factTokenMemoMaxEntries = 16384

var factTokenMemo = struct {
	mu sync.RWMutex
	m  map[string][]string
}{m: make(map[string][]string, 1024)}

// factHaystack is the complete input to fact tokenization: the memory's text
// plus its taxonomy paths with dots split, so "architecture.sync.auth"
// matches "sync". It is also the memo key, so anything that changes a fact's
// tokens must change this string.
func factHaystack(f factRecord) string {
	return f.Text + " " + strings.ReplaceAll(strings.Join(f.Paths, " "), ".", " ")
}

// factSearchTokens are the indexable tokens of one fact: its text plus its
// taxonomy paths. Facts index BOTH plain lowercase tokens ("mysql") and the
// camel-split form the history normalizer produces ("my sql"), so a query
// matches whichever shape the asker types. The plain form is what the
// shipped-decision eval measured (trail #278); the camel-split additions only
// widen reachability.
//
// Memoized on the haystack. The returned slice is SHARED with the memo and
// with every other caller holding the same content, so callers must treat it
// as read-only. It is returned with its capacity clipped to its length, so a
// caller that appends is forced to copy instead of writing into the memo's
// backing array.
func factSearchTokens(f factRecord) []string {
	key := factHaystack(f)

	factTokenMemo.mu.RLock()
	tokens, ok := factTokenMemo.m[key]
	factTokenMemo.mu.RUnlock()
	if ok {
		return tokens
	}

	tokens = tokenizeFactHaystack(key)
	tokens = tokens[:len(tokens):len(tokens)]

	factTokenMemo.mu.Lock()
	if len(factTokenMemo.m) >= factTokenMemoMaxEntries {
		factTokenMemo.m = make(map[string][]string, 1024)
	}
	factTokenMemo.m[key] = tokens
	factTokenMemo.mu.Unlock()
	return tokens
}

// resetFactTokenMemo drops every memoized entry. Tests that assert on memo
// occupancy call it so one test's corpus cannot satisfy another's lookups.
func resetFactTokenMemo() {
	factTokenMemo.mu.Lock()
	factTokenMemo.m = make(map[string][]string, 1024)
	factTokenMemo.mu.Unlock()
}

// factTokenMemoLen reports how many entries the memo holds, for tests.
func factTokenMemoLen() int {
	factTokenMemo.mu.RLock()
	defer factTokenMemo.mu.RUnlock()
	return len(factTokenMemo.m)
}
