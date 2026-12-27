package cli

import (
	"sort"
	"strings"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// memory_reach.go inverts the vitality join.
//
// `memories vitality` is receipt-major: it walks the rollup, so a memory that
// has never been served is structurally absent from its output. That hides the
// only population worth acting on. Reach walks the STORE instead and asks each
// memory whether a receipt exists, which is the same data read the other way
// round.
//
// Everything here is read-only, deterministic and token-free. It adds no
// ranking, no gating and no deletion: the Phase 1 contract in
// docs/memory_lifecycle_plan.md is that this layer records and reports only.
//
// Honesty rules this file exists to keep:
//   - Reach is reported ONLY when the ledger was actually readable. A missing
//     or corrupt sidecar must never render as "100% never served".
//   - The rollup is capped (factsVitalityRollupMaxFacts) and evicts. At the cap
//     an absent receipt no longer proves a memory was never served, so reach
//     reports the doubt instead of a number it cannot stand behind.
//   - Only active memories count. A served memory that has since been retracted
//     or has left the store is a receipt without a subject; it is excluded from
//     the corpus and surfaced separately rather than inflating the numerator.

// memoryReachGroup is one row of a reach breakdown: how many active memories
// carry this kind (or category) and how many of them a read surface has ever
// emitted.
type memoryReachGroup struct {
	Name        string `json:"name"`
	Memories    int    `json:"memories"`
	Served      int    `json:"served"`
	NeverServed int    `json:"never_served"`
}

// memoryReachSummary answers "which memories are not earning their place".
type memoryReachSummary struct {
	Memories    int `json:"memories"`
	Characters  int `json:"characters"`
	Served      int `json:"served"`
	NeverServed int `json:"never_served"`
	// ServedMissing counts receipts whose memory is no longer an active record.
	// They are evidence of past serves, not of present corpus reach.
	ServedMissing int                `json:"served_missing,omitempty"`
	ByKind        []memoryReachGroup `json:"by_kind,omitempty"`
	ByCategory    []memoryReachGroup `json:"by_category,omitempty"`
	// Uncertain marks a rollup at its eviction cap: absence of a receipt no
	// longer proves absence of a serve, so NeverServed is an upper bound.
	Uncertain bool `json:"uncertain,omitempty"`
	// Receipts is how many serve events the ledger holds. Zero is the honest
	// trap in this whole report: a branch that has never been read and a branch
	// whose ledger was reset by the flat-store migration both produce an empty
	// ledger, and both would otherwise render as "100% never served" — an
	// indictment of the corpus for something that happened to the sidecar.
	Receipts int `json:"receipts"`
	// Unmeasured reports that state. Reach is withheld rather than zeroed.
	Unmeasured bool `json:"unmeasured,omitempty"`
}

// reachCategoryOf returns the taxonomy top level a memory is counted under.
// A memory with several paths is counted ONCE, under its first — the corpus
// total has to equal the sum of the categories or the breakdown contradicts
// the headline. (`memories tree` deliberately does the opposite and lists a
// memory under every path it carries; that view answers "what is filed here",
// this one answers "how big is the corpus".)
func reachCategoryOf(f factRecord) string {
	for _, p := range f.Paths {
		if top := factstore.TopLevel(p); top != "" {
			return top
		}
	}
	return "uncategorised"
}

// memoryTextCharacters counts runes of memory text, not bytes of the stored
// record. Runes are what a reader sees and what a context budget is quoted in;
// the record also carries ids, paths and provenance that no surface emits.
func memoryTextCharacters(text string) int {
	return len([]rune(text))
}

// buildMemoryReach walks the active store and asks the rollup whether each
// memory was ever served. served must be the set of memory ids carrying at
// least one receipt; atCap reports that the rollup is at its eviction bound.
func buildMemoryReach(facts []factRecord, served map[string]struct{}, atCap bool, receipts int) memoryReachSummary {
	summary := memoryReachSummary{Uncertain: atCap, Receipts: receipts, Unmeasured: receipts == 0}
	kinds := map[string]*memoryReachGroup{}
	cats := map[string]*memoryReachGroup{}
	active := map[string]struct{}{}

	for _, f := range facts {
		if f.Status != factStatusActive {
			continue
		}
		active[f.ID] = struct{}{}
		_, hit := served[f.ID]

		summary.Memories++
		summary.Characters += memoryTextCharacters(f.Text)
		if hit {
			summary.Served++
		} else {
			summary.NeverServed++
		}

		for _, bucket := range []struct {
			into map[string]*memoryReachGroup
			name string
		}{
			{kinds, factstore.KindOrInferred(f)},
			{cats, reachCategoryOf(f)},
		} {
			g := bucket.into[bucket.name]
			if g == nil {
				g = &memoryReachGroup{Name: bucket.name}
				bucket.into[bucket.name] = g
			}
			g.Memories++
			if hit {
				g.Served++
			} else {
				g.NeverServed++
			}
		}
	}

	// A receipt whose memory is no longer active is not corpus reach. Counting
	// it would let Served exceed the number of memories that exist.
	for id := range served {
		if _, ok := active[id]; !ok {
			summary.ServedMissing++
		}
	}

	summary.ByKind = sortedReachGroups(kinds)
	summary.ByCategory = sortedReachGroups(cats)
	return summary
}

// sortedReachGroups orders by corpus size descending, then by name, so the
// biggest population to act on leads and the order never depends on map
// iteration.
func sortedReachGroups(in map[string]*memoryReachGroup) []memoryReachGroup {
	out := make([]memoryReachGroup, 0, len(in))
	for _, g := range in {
		out = append(out, *g)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Memories != out[b].Memories {
			return out[a].Memories > out[b].Memories
		}
		return out[a].Name < out[b].Name
	})
	return out
}

// reachPercent renders a share without dividing by zero and without rounding a
// non-empty population to 0%, which beside a non-zero count reads as a bug.
func reachPercent(part, whole int) float64 {
	if whole <= 0 {
		return 0
	}
	pct := 100 * float64(part) / float64(whole)
	if part > 0 && pct < 0.1 {
		return 0.1
	}
	return pct
}

// neverServedEntry is one listed memory with no receipt.
type neverServedEntry struct {
	ID       string `json:"id"`
	Kind     string `json:"kind,omitempty"`
	Category string `json:"category,omitempty"`
	Path     string `json:"path,omitempty"`
	Text     string `json:"text,omitempty"`
}

// neverServedMemories lists active memories carrying no receipt, optionally
// narrowed to one kind or category. Ordering is by id so a run is reproducible
// and two runs can be diffed; receipts carry no "never" timestamp to sort on.
func neverServedMemories(facts []factRecord, served map[string]struct{}, kind, category string, limit int) []neverServedEntry {
	kind = strings.ToLower(strings.TrimSpace(kind))
	category = strings.ToLower(strings.TrimSpace(category))
	out := []neverServedEntry{}
	for _, f := range facts {
		if f.Status != factStatusActive {
			continue
		}
		if _, hit := served[f.ID]; hit {
			continue
		}
		k := factstore.KindOrInferred(f)
		c := reachCategoryOf(f)
		if kind != "" && !strings.EqualFold(k, kind) {
			continue
		}
		if category != "" && !strings.EqualFold(c, category) {
			continue
		}
		entry := neverServedEntry{ID: f.ID, Kind: k, Category: c, Text: f.Text}
		if len(f.Paths) > 0 {
			entry.Path = f.Paths[0]
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
