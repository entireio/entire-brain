package cli

import (
	"fmt"
	"testing"
)

// benchFacts builds a corpus whose text has the camelCase shape real
// engineering memories carry, so the camel-split tokenizer pass does the work
// it does in production rather than a cheaper ASCII-only path.
func benchFacts(n int) []factRecord {
	facts := make([]factRecord, n)
	for i := range facts {
		facts[i] = factRecord{
			ID:     fmt.Sprintf("fact:%024d", i),
			Text:   fmt.Sprintf("MySQLConnection poolSize retryBackoff durable memories about architecture constraints recorded by agents in session %d", i),
			Status: factStatusActive,
			Paths:  []string{"architecture.retrieval.decision"},
		}
	}
	return facts
}

// BenchmarkBM25CorpusCold is the per-query cost with nothing memoized: what
// every query paid before, and what the first query in a process still pays.
func BenchmarkBM25CorpusCold(b *testing.B) {
	for _, n := range []int{467, 1209, 3701} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			facts := benchFacts(n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resetFactTokenMemo()
				_ = newBM25Corpus(facts)
			}
		})
	}
}

// BenchmarkBM25CorpusWarm is the per-query cost once the corpus has been seen
// — the case every multi-query consumer is in after its first query.
func BenchmarkBM25CorpusWarm(b *testing.B) {
	for _, n := range []int{467, 1209, 3701} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			facts := benchFacts(n)
			resetFactTokenMemo()
			_ = newBM25Corpus(facts)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = newBM25Corpus(facts)
			}
		})
	}
}
