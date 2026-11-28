package cli

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

func rankFactsInStore(ctx context.Context, env base.EntireEnv, snapshot factstore.RepositorySnapshot, source, candidates []factRecord, query string, limit int, includeAll bool) ([]factRecord, error) {
	return rankFactsPreparedAt(ctx, env, snapshot.BrainDir, source, candidates, query, limit, includeAll, time.Now(), true, snapshot.Current)
}

// rankFactsIndexedAt never supplies record payloads. Its source and candidates
// are the authoritative records already loaded for this request, after each
// surface's existing source/global visibility decisions. Derived-cache failures
// retain the scanner; cancellation is never converted to a successful fallback.
func rankFactsIndexedAt(ctx context.Context, env base.EntireEnv, scope string, source, candidates []factRecord, query string, limit int, includeAll bool, now time.Time) ([]factRecord, error) {
	return rankFactsPreparedAt(ctx, env, scope, source, candidates, query, limit, includeAll, now, false, nil)
}

// Measurements favor scanning tiny or strongly filtered corpora. Keep the
// content threshold between the measured 256/512-record crossover, and scan when more
// than a quarter of source text is outside the selected corpus. These are
// optional-cache decisions; they never limit canonical storage or visibility.
func preferFactIndex(source, selected []factRecord) bool {
	if len(source) > factIndexMaxDocuments {
		return false
	}
	var selectedBytes int64
	for i := range selected {
		selectedBytes += int64(len(selected[i].Text))
		if selectedBytes > factIndexMaxSourceBytes {
			return false
		}
	}
	if selectedBytes < 64<<10 {
		return false
	}
	var sourceBytes int64
	for i := range source {
		sourceBytes += int64(len(source[i].Text))
		if sourceBytes > factIndexMaxSourceBytes {
			return false
		}
	}

	return selectedBytes >= 64<<10 && selectedBytes*4 >= sourceBytes*3
}

func rankFactsPreparedAt(ctx context.Context, env base.EntireEnv, scope string, source, candidates []factRecord, query string, limit int, includeAll bool, now time.Time, adaptive bool, canPublish func() bool) ([]factRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var index *factPreparedIndex
	prepare := func(eligible []factRecord, terms, locus []string) factScores {
		// No term can match a stopword-only query. Avoid cache I/O and builds.
		if len(terms) == 0 || len(eligible) == 0 {
			return func(int, factRecord) float64 { return 0 }
		}
		if adaptive && !preferFactIndex(source, eligible) {
			return prepareScannedFactScores(eligible, terms, locus)
		}
		var err error
		index, err = openFactPreparedIndexWithGuard(ctx, env, scope, source, canPublish)
		if err == nil {
			var scores factScores
			scores, err = prepareIndexedFactScores(ctx, index, source, eligible, terms, locus)
			if err == nil {
				return scores
			}
		}
		if ctx.Err() != nil {
			return func(int, factRecord) float64 { return 0 }
		}
		return prepareScannedFactScores(eligible, terms, locus)
	}
	result := rankFactsAtWithScores(candidates, query, limit, includeAll, now, prepare)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

// sameFactIndexOrder proves the selected records have the exact lexical inputs
// already verified for this revision. Both sequences come from the current
// canonical load. Payload fields do not participate in lexical preparation.
func sameFactIndexOrder(source, facts []factRecord) bool {
	if len(source) != len(facts) {
		return false
	}
	for i := range source {
		if source[i].Text != facts[i].Text || !slices.Equal(source[i].Paths, facts[i].Paths) {
			return false
		}
	}
	return true
}

func matchFactIndexPositions(ctx context.Context, index *factPreparedIndex, facts []factRecord) ([][]int, int, error) {
	// Keys cover exactly the input to document tokenization. Current payloads
	// supply all metadata and loci; duplicate selections still count separately.
	bySignature := make(map[factIndexSignature]int, len(index.lengths))
	for i, signature := range index.signatures {
		if index.lengths[i] < 0 {
			return nil, 0, fmt.Errorf("negative lexical document length")
		}
		bySignature[signature] = i
	}
	positions := make([][]int, len(index.lengths))
	totalLength := 0
	for i, fact := range facts {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		signature, err := factIndexRecordSignature(fact)
		if err != nil {
			return nil, 0, err
		}
		position, ok := bySignature[signature]
		if !ok {
			return nil, 0, fmt.Errorf("selected fact absent from lexical snapshot")
		}
		positions[position] = append(positions[position], i)
		totalLength += index.lengths[position]
	}
	return positions, totalLength, nil
}

func prepareIndexedFactScores(ctx context.Context, index *factPreparedIndex, source, facts []factRecord, terms, queryLocus []string) (factScores, error) {
	var positions [][]int
	totalLength := 0
	if sameFactIndexOrder(source, facts) {
		for _, length := range index.lengths {
			totalLength += length
		}
	} else {
		var err error
		positions, totalLength, err = matchFactIndexPositions(ctx, index, facts)
		if err != nil {
			return nil, err
		}
	}
	average := float64(totalLength) / float64(len(facts))
	scores := make([]float64, len(facts))
	for _, term := range terms {
		postings, err := index.postings(ctx, term)
		if err != nil {
			return nil, err
		}
		// For the full source, the decoder has already checked the posting
		// bounds and each posting corresponds to one eligible document.
		if positions == nil {
			for _, posting := range postings {
				scores[posting.Document] += factBM25TermScore(float64(len(facts)), float64(len(postings)), float64(posting.Frequency), float64(index.lengths[posting.Document]), average)
			}
			continue
		}
		df := 0
		for _, posting := range postings {
			if posting.Document < 0 || posting.Document >= len(index.lengths) || posting.Frequency <= 0 || posting.Frequency > index.lengths[posting.Document] {
				return nil, fmt.Errorf("invalid lexical posting")
			}
			df += len(positions[posting.Document])
		}
		if df > len(facts) {
			return nil, fmt.Errorf("invalid lexical document frequency")
		}
		// Accumulate in query order, exactly as the scanner does for each doc.
		for _, posting := range postings {
			for _, i := range positions[posting.Document] {
				scores[i] += factBM25TermScore(float64(len(facts)), float64(df), float64(posting.Frequency), float64(index.lengths[posting.Document]), average)
			}
		}
	}
	return func(i int, fact factRecord) float64 {
		if ctx.Err() != nil || scores[i] <= 0 {
			return 0
		}
		score := scores[i]
		if len(queryLocus) > 0 {
			if overlap := factstore.LocusOverlapTokens(queryLocus, base.FactLocusOf(fact)); overlap > 0 {
				score += float64(overlap) * bm25LocusBoost
			}
		}
		return score
	}, nil
}
