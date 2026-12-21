package cli

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
)

// Extraction durably stages candidates; this pass batches related candidates
// across sessions and applies results in deterministic order. Only explicit new
// decisions and candidates outside the lexical prefilter publish automatically.
// Every non-identical merge/supersede publishes both facts cross-linked,
// regardless of model confidence — the review queue that used to adjudicate
// them was removed with the per-branch stores; the nightly compaction loop
// settles coexisting conflicts (COR-2273). Failed decisions remain staged for
// a later retry.
//
// The lexical prefilter is a cost heuristic, not an equivalence or contradiction
// test. It may miss paraphrases; its shortcut preserves text instead of deleting
// or superseding an existing statement. Semantic accuracy is tracked separately
// in COR-2215.
const reconcileFlagThreshold = 0.20

// reconcileBatchStats is what the pass reports up to the distill summary, so
// the staging flow is visible rather than looking like missing facts.
type reconcileBatchStats struct {
	Candidates   int // staged candidates adjudicated (includes resumed leftovers)
	Promoted     int // auto-promoted to active with no agent call
	Clusters     int // similarity clusters sent to the agent
	AgentCalls   int // actual agent round-trips (waves across all clusters)
	SessionDupes int // same-session re-extractions dropped before adjudication
}

// Checkpoint distillation re-reads a session's transcript (regenerated compact
// transcripts and re-keyed duplicate export rows defeat the chunk cache), so
// one learning re-surfaces at every checkpoint with drifted wording and a
// fresh content-derived id (COR-2502). Within ONE session a candidate that
// near-matches an already-recorded statement is that re-extraction, not
// independent evidence, so it is dropped before adjudication: no agent call,
// no published copy, and no resurrection of a retracted or superseded twin.
// Cross-session near-matches are untouched — they stay the agent's call.
//
// Both thresholds must pass. The overlap coefficient alone scores 1.0 for a
// short statement contained in a longer one, which a later extraction pass can
// legitimately produce by splitting a fact; Jaccard rejects that containment
// case while the field twins (one swapped word, an appended clause) clear both.
const (
	sessionDupOverlapThreshold = 0.85
	sessionDupJaccardThreshold = 0.6
)

func sameSessionNearMatch(candidate, stored factRecord, sessions map[string]struct{}) bool {
	shared := false
	for _, a := range stored.Provenance {
		if a.SessionID == "" {
			continue
		}
		if _, ok := sessions[a.SessionID]; ok {
			shared = true
			break
		}
	}
	if !shared {
		return false
	}
	return factTextOverlap(candidate.Text, stored.Text) >= sessionDupOverlapThreshold &&
		factTextJaccard(candidate.Text, stored.Text) >= sessionDupJaccardThreshold
}

// dropSameSessionReExtractions removes candidates that near-match a stored
// fact (any status) or a fellow candidate sharing a session anchor. Candidates
// arrive oldest-first; scanning newest-first keeps the newest wording when a
// run carries twins (duplicate export rows of one session), while a twin of a
// stored fact is dropped in the stored fact's favor.
// ponytail: a dropped twin's refinements and newer checkpoint anchor are lost
// with it; the upgrade path is merging its anchors into the kept fact.
func dropSameSessionReExtractions(candidates, rest []factRecord) ([]factRecord, int) {
	if len(candidates) == 0 {
		return candidates, 0
	}
	keep := make([]bool, len(candidates))
	var kept []factRecord
	for i := len(candidates) - 1; i >= 0; i-- {
		c := candidates[i]
		sessions := make(map[string]struct{}, len(c.Provenance))
		for _, a := range c.Provenance {
			if a.SessionID != "" {
				sessions[a.SessionID] = struct{}{}
			}
		}
		dropped := false
		if len(sessions) > 0 {
			for _, f := range rest {
				if sameSessionNearMatch(c, f, sessions) {
					dropped = true
					break
				}
			}
			for _, f := range kept {
				if dropped {
					break
				}
				if sameSessionNearMatch(c, f, sessions) {
					dropped = true
				}
			}
		}
		if !dropped {
			keep[i] = true
			kept = append(kept, c)
		}
	}
	if len(kept) == len(candidates) {
		return candidates, 0
	}
	out := candidates[:0]
	for i, c := range candidates {
		if keep[i] {
			out = append(out, c)
		}
	}
	return out, len(candidates) - len(out)
}

func appendUniqueFactID(ids []string, id string) []string {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// reconcileStagedCandidates adjudicates the branch's candidate-status facts
// and returns the updated fact set, stats, and warnings. A branch with no
// candidates is returned unchanged at zero cost.
func reconcileStagedCandidates(ctx context.Context, run base.DistillAgentRunner, agentArgs []string, facts []factRecord, repoDir string, timeout time.Duration, concurrency int, now time.Time) ([]factRecord, reconcileBatchStats, []string) {
	var stats reconcileBatchStats
	rest := make([]factRecord, 0, len(facts))
	var candidates []factRecord
	for _, f := range facts {
		if f.Status == factStatusCandidate {
			// EVERY staged candidate is adjudicated — including, once, legacy
			// candidates a queued proposal used to hold back. The review queue
			// is retired, and the alternatives are both worse: skipping them
			// strands facts that only `memories review` could ever publish, and
			// replaying the stale queue applies old adjudications against a
			// store that has moved on. On the first distill after upgrading
			// they re-enter adjudication and publish under keep-both; a
			// leftover proposals.ndjson is inert (privacy cleanup deletes it,
			// the store migration drops it).
			f.Status = factStatusActive
			candidates = append(candidates, f)
			continue
		}
		rest = append(rest, f)
	}
	stats.Candidates = len(candidates)
	if len(candidates) == 0 {
		return facts, stats, nil
	}
	// Chronological, then by id: the order the serial design adjudicated in,
	// and what makes a --force replay deterministic.
	sort.SliceStable(candidates, func(i, j int) bool {
		if !candidates[i].UpdatedAt.Equal(candidates[j].UpdatedAt) {
			return candidates[i].UpdatedAt.Before(candidates[j].UpdatedAt)
		}
		return candidates[i].ID < candidates[j].ID
	})

	candidates, stats.SessionDupes = dropSameSessionReExtractions(candidates, rest)

	flagged, clusters, anchored := clusterFlaggedCandidates(candidates, rest)

	var warnings []string
	// Conflict pairs are cross-linked AFTER every ruling has been applied (see
	// the loop before the return): a ruling's target can be a cluster member a
	// later action publishes — it was comparison context in the agent's
	// EXISTING list — so linking at apply time would silently skip the pair
	// and hide it from the compaction loop.
	var conflictPairs [][2]string
	applyOne := func(records []factRecord, action factAction) []factRecord {
		c := action.Candidate
		if action.Kind == factActionNew {
			c.Status = factStatusActive
			return upsertFact(records, c)
		}
		if action.Kind == factActionDefer {
			// Keep the candidate staged so the next distill run retries it.
			c.Status = factStatusCandidate
			return upsertFact(records, c)
		}
		// merge/supersede: publish the candidate and keep both facts active,
		// without rewriting either side. The review queue that used to
		// adjudicate these left with the per-branch stores; the nightly
		// compaction loop settles coexisting conflicts (COR-2273).
		c.Status = factStatusActive
		if action.TargetID != c.ID {
			conflictPairs = append(conflictPairs, [2]string{c.ID, action.TargetID})
		}
		return upsertFact(records, c)
	}
	// Unflagged candidates first: nothing stored or staged resembles them, so
	// they are new by the same reasoning as the no-facts-at-paths shortcut.
	for i, c := range candidates {
		if flagged[i] {
			continue
		}
		stats.Promoted++
		rest = applyOne(rest, factAction{Kind: factActionNew, Confidence: 1.0, Candidate: c})
	}

	// Each cluster's agent calls run concurrently (clusters are disjoint);
	// rulings are collected and applied afterwards in cluster order, so the
	// result is independent of completion order.
	type clusterResult struct {
		elected  *factRecord
		actions  []factAction
		warnings []string
		calls    int
	}
	results := make([]clusterResult, len(clusters))
	limit := concurrency
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for ci, cluster := range clusters {
		wg.Add(1)
		go func(ci int, cluster []int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			members := make([]factRecord, len(cluster))
			for k, idx := range cluster {
				members[k] = candidates[idx]
			}
			var res clusterResult
			remaining := members
			if !anchored[ci] {
				// A candidate-only cluster: the earliest member is new by
				// election — nothing before it exists to merge into — and
				// holding it out gives the cluster a non-empty EXISTING list so
				// same-run near-duplicates are still adjudicated rather than
				// silently both stored. A cluster anchored to a stored fact
				// adjudicates every member, the stored fact is the EXISTING.
				res.elected = &members[0]
				remaining = members[1:]
			}
			for len(remaining) > 0 {
				wave := remaining
				if len(wave) > maxReconcileExisting {
					wave = wave[:maxReconcileExisting]
				}
				remaining = remaining[len(wave):]
				// EXISTING for this wave: the branch's stored facts plus every
				// cluster member not in the wave — the elected head and any
				// other waves — so the agent can merge within the run.
				// Other waves are comparison context, not published facts. A
				// proposal against a staged target must wait for that target's
				// review before it can be applied.
				activeArg := make([]factRecord, 0, len(rest)+len(members)-len(wave))
				activeArg = append(activeArg, rest...)
				inWave := make(map[string]struct{}, len(wave))
				for _, w := range wave {
					inWave[w.ID] = struct{}{}
				}
				for _, m := range members {
					if _, ok := inWave[m.ID]; !ok {
						activeArg = append(activeArg, m)
					}
				}
				called := false
				counting := func(ctx context.Context, dir string, args []string, input []byte, timeout time.Duration) (string, error) {
					called = true
					return run(ctx, dir, args, input, timeout)
				}
				actions, warns := reconcileChunkCandidates(ctx, counting, agentArgs, wave, activeArg, repoDir, timeout)
				if called {
					res.calls++
				}
				res.actions = append(res.actions, actions...)
				res.warnings = append(res.warnings, warns...)
			}
			results[ci] = res
		}(ci, cluster)
	}
	wg.Wait()

	for _, res := range results {
		stats.Clusters++
		stats.AgentCalls += res.calls
		warnings = append(warnings, res.warnings...)
		if res.elected != nil {
			rest = applyOne(rest, factAction{Kind: factActionNew, Confidence: 1.0, Candidate: *res.elected})
		}
		// Apply explicit new decisions first; merge/supersede decisions keep
		// both sides active and never change either side's text or retire a
		// target.
		for _, action := range res.actions {
			if action.Kind == factActionNew {
				rest = applyOne(rest, action)
			}
		}
		for _, action := range res.actions {
			if action.Kind != factActionNew {
				rest = applyOne(rest, action)
			}
		}
	}
	// Cross-link each adjudicated conflict pair once both sides have landed,
	// independent of the order the rulings published them. A pair whose target
	// never landed (a hallucinated id) stays unlinked: the ruling is advisory
	// and the candidate is already published.
	for _, pair := range conflictPairs {
		ci, ti := indexOfFact(rest, pair[0]), indexOfFact(rest, pair[1])
		if ci < 0 || ti < 0 {
			continue
		}
		rest[ci].RelatedIDs = appendUniqueFactID(rest[ci].RelatedIDs, rest[ti].ID)
		rest[ti].RelatedIDs = appendUniqueFactID(rest[ti].RelatedIDs, rest[ci].ID)
	}
	return rest, stats, warnings
}

// clusterFlaggedCandidates reports which candidates need the agent, groups
// them into disjoint clusters, and reports per cluster whether any member was
// flagged against a STORED active fact (anchored) rather than only against
// fellow candidates. A candidate is flagged when any statement at a shared
// taxonomy path — stored active fact or fellow candidate — scores at or above
// reconcileFlagThreshold; flagged candidates sharing a near-duplicate relation
// (directly, or through a common stored fact) join one cluster so the agent
// rules on the whole family together.
func clusterFlaggedCandidates(candidates, rest []factRecord) ([]bool, [][]int, []bool) {
	flagged := make([]bool, len(candidates))
	parent := make([]int, len(candidates))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) { parent[find(a)] = find(b) }

	sharePath := func(a, b []string) bool {
		for _, p := range a {
			for _, q := range b {
				if p == q {
					return true
				}
			}
		}
		return false
	}

	// Candidate vs stored active facts: flag, and union candidates flagged
	// against the same stored fact (they will share its EXISTING row).
	activeNeighbor := make([]bool, len(candidates))
	firstByFact := map[string]int{}
	for i, c := range candidates {
		for _, f := range rest {
			if f.Status != factStatusActive || !sharePath(c.Paths, f.Paths) {
				continue
			}
			if factTextOverlap(c.Text, f.Text) < reconcileFlagThreshold {
				continue
			}
			flagged[i] = true
			activeNeighbor[i] = true
			if j, ok := firstByFact[f.ID]; ok {
				union(i, j)
			} else {
				firstByFact[f.ID] = i
			}
		}
	}
	// Candidate vs candidate.
	for i := range candidates {
		for j := i + 1; j < len(candidates); j++ {
			if !sharePath(candidates[i].Paths, candidates[j].Paths) {
				continue
			}
			if factTextOverlap(candidates[i].Text, candidates[j].Text) < reconcileFlagThreshold {
				continue
			}
			flagged[i], flagged[j] = true, true
			union(i, j)
		}
	}
	groups := map[int][]int{}
	for i, isFlagged := range flagged {
		if isFlagged {
			root := find(i)
			groups[root] = append(groups[root], i)
		}
	}
	roots := make([]int, 0, len(groups))
	for root := range groups {
		roots = append(roots, root)
	}
	// Cluster order: by earliest member, so application order is chronological
	// like the serial design's and independent of map iteration.
	sort.Slice(roots, func(a, b int) bool { return groups[roots[a]][0] < groups[roots[b]][0] })
	clusters := make([][]int, 0, len(roots))
	anchored := make([]bool, 0, len(roots))
	for _, root := range roots {
		members := groups[root]
		sort.Ints(members)
		clusters = append(clusters, members)
		hasActive := false
		for _, m := range members {
			if activeNeighbor[m] {
				hasActive = true
				break
			}
		}
		anchored = append(anchored, hasActive)
	}
	return flagged, clusters, anchored
}
