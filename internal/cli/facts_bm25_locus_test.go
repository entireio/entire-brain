package cli

import "testing"

func TestFactBM25ScoreEmptyLocusAddsNoPreparationAllocations(t *testing.T) {
	// AllocsPerRun temporarily changes GOMAXPROCS, so this test runs serially.
	fact := factRecord{ID: "one", Text: "checkpoint `facts_query.go`"}
	corpus := newBM25Corpus([]factRecord{fact})
	terms := factQueryTerms("checkpoint")
	want := corpus.bm25Score(0, terms)
	if got := factBM25Score(fact, corpus, 0, terms, nil); got != want || got <= 0 {
		t.Fatalf("empty-locus score=%v; want%v", got, want)
	}
	var score float64
	core := testing.AllocsPerRun(100, func() { score = corpus.bm25Score(0, terms) })
	withoutLocus := testing.AllocsPerRun(100, func() { score = factBM25Score(fact, corpus, 0, terms, nil) })
	if withoutLocus > core {
		t.Fatalf("empty-locus scoring added preparation allocations: core=%v total=%v", core, withoutLocus)
	}
	if score != want {
		t.Fatal("scoring changed during allocation measurement")
	}
}
