package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// reachFact builds a store record with an explicit kind and taxonomy path, so
// the breakdowns under test are driven by the record rather than by inference.
func reachFact(id, kind string, paths []string, status string, text string) factRecord {
	return factRecord{
		ID:        id,
		Paths:     paths,
		Kind:      kind,
		Text:      text,
		Status:    status,
		Branch:    "main",
		Origin:    factstore.OriginAuthored,
		CreatedAt: time.Unix(0, 0).UTC(),
		UpdatedAt: time.Unix(0, 0).UTC(),
	}
}

func servedSet(ids ...string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

func TestMemoryReachCountsEveryActiveMemoryOnce(t *testing.T) {
	facts := []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "one"),
		// Two paths. `memories tree` lists a memory under each; reach must not,
		// or the categories stop summing to the corpus.
		reachFact("b", "gotcha", []string{"constraints.io.rule", "workflow.ci.rule"}, factStatusActive, "two"),
		reachFact("c", "preference", []string{"preferences.style.rule"}, factStatusActive, "three"),
	}
	reach := buildMemoryReach(facts, servedSet("a"), false, 1)

	if reach.Memories != 3 {
		t.Fatalf("corpus = %d, want 3", reach.Memories)
	}
	if reach.Served != 1 || reach.NeverServed != 2 {
		t.Fatalf("served/never = %d/%d, want 1/2", reach.Served, reach.NeverServed)
	}
	total := 0
	for _, g := range reach.ByCategory {
		total += g.Memories
	}
	if total != reach.Memories {
		t.Fatalf("categories sum to %d, corpus is %d — a multi-path memory was counted twice", total, reach.Memories)
	}
	total = 0
	for _, g := range reach.ByKind {
		total += g.Memories
	}
	if total != reach.Memories {
		t.Fatalf("kinds sum to %d, corpus is %d", total, reach.Memories)
	}
}

func TestMemoryReachExcludesNonActiveMemories(t *testing.T) {
	facts := []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "live"),
		reachFact("b", "decision", []string{"architecture.data.flow"}, factStatusRetracted, "gone"),
		reachFact("c", "decision", []string{"architecture.data.flow"}, factStatusSuperseded, "replaced"),
	}
	reach := buildMemoryReach(facts, servedSet(), false, 1)
	if reach.Memories != 1 {
		t.Fatalf("corpus = %d, want 1 — retracted and superseded memories are not part of the corpus", reach.Memories)
	}
}

func TestMemoryReachDoesNotCountReceiptsForDepartedMemories(t *testing.T) {
	facts := []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "live"),
		reachFact("b", "decision", []string{"architecture.data.flow"}, factStatusRetracted, "gone"),
	}
	// "b" was served before it was retracted; "ghost" has left the store
	// entirely. Neither is corpus reach, or served could exceed the corpus.
	reach := buildMemoryReach(facts, servedSet("b", "ghost"), false, 1)

	if reach.Served != 0 {
		t.Fatalf("served = %d, want 0 — a receipt without an active memory is not reach", reach.Served)
	}
	if reach.Memories != 1 || reach.NeverServed != 1 {
		t.Fatalf("corpus/never = %d/%d, want 1/1", reach.Memories, reach.NeverServed)
	}
	if reach.ServedMissing != 2 {
		t.Fatalf("served_missing = %d, want 2", reach.ServedMissing)
	}
	if reach.Served > reach.Memories {
		t.Fatalf("served %d exceeds corpus %d", reach.Served, reach.Memories)
	}
}

func TestMemoryReachBreakdownsCarryTheirOwnServedCounts(t *testing.T) {
	facts := []factRecord{
		reachFact("a1", "closed-negative", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("a2", "closed-negative", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("p1", "preference", []string{"preferences.style.rule"}, factStatusActive, "x"),
		reachFact("p2", "preference", []string{"preferences.style.rule"}, factStatusActive, "x"),
		reachFact("p3", "preference", []string{"preferences.style.rule"}, factStatusActive, "x"),
	}
	reach := buildMemoryReach(facts, servedSet("a1", "a2"), false, 1)

	byKind := map[string]memoryReachGroup{}
	for _, g := range reach.ByKind {
		byKind[g.Name] = g
	}
	if got := byKind["closed-negative"]; got.Memories != 2 || got.Served != 2 || got.NeverServed != 0 {
		t.Fatalf("closed-negative = %+v, want 2 memories / 2 served / 0 never", got)
	}
	if got := byKind["preference"]; got.Memories != 3 || got.Served != 0 || got.NeverServed != 3 {
		t.Fatalf("preference = %+v, want 3 memories / 0 served / 3 never", got)
	}
	// Largest population first: the breakdown exists to point at what to act on.
	if reach.ByKind[0].Name != "preference" {
		t.Fatalf("first kind = %q, want preference (3 beats 2)", reach.ByKind[0].Name)
	}
}

func TestMemoryReachFlagsAnEvictingRollupAsUncertain(t *testing.T) {
	facts := []factRecord{reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "x")}
	if reach := buildMemoryReach(facts, servedSet(), false, 1); reach.Uncertain {
		t.Fatalf("a rollup below the cap must not be uncertain")
	}
	if reach := buildMemoryReach(facts, servedSet(), true, 1); !reach.Uncertain {
		t.Fatalf("at the eviction cap an absent receipt no longer proves a memory was never served")
	}
}

func TestMemoryReachHandlesAnEmptyCorpus(t *testing.T) {
	reach := buildMemoryReach(nil, servedSet(), false, 1)
	if reach.Memories != 0 || reach.Served != 0 {
		t.Fatalf("empty corpus = %+v", reach)
	}
	if got := reachPercent(0, 0); got != 0 {
		t.Fatalf("reachPercent(0,0) = %v, want 0 and no panic", got)
	}
}

func TestReachPercentNeverRoundsANonEmptyShareToZero(t *testing.T) {
	// 2 of 3,700 is 0.054%. Printing "0.0%" beside a count of 2 reads as a bug.
	if got := reachPercent(2, 3700); got != 0.1 {
		t.Fatalf("reachPercent(2,3700) = %v, want 0.1", got)
	}
	if got := reachPercent(0, 3700); got != 0 {
		t.Fatalf("reachPercent(0,3700) = %v, want a true zero", got)
	}
}

func TestMemoryReachCountsRunesNotBytes(t *testing.T) {
	facts := []factRecord{reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "é·—")}
	reach := buildMemoryReach(facts, servedSet(), false, 1)
	if reach.Characters != 3 {
		t.Fatalf("characters = %d, want 3 runes (the string is 7 bytes)", reach.Characters)
	}
}

func TestNeverServedListNarrowsAndOrders(t *testing.T) {
	facts := []factRecord{
		reachFact("c3", "preference", []string{"preferences.style.rule"}, factStatusActive, "x"),
		reachFact("a1", "preference", []string{"preferences.tone.rule"}, factStatusActive, "x"),
		reachFact("b2", "decision", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("d4", "preference", []string{"preferences.style.rule"}, factStatusActive, "x"),
		reachFact("e5", "preference", []string{"preferences.style.rule"}, factStatusRetracted, "x"),
	}
	served := servedSet("d4")

	all := neverServedMemories(facts, served, "", "", 0)
	if len(all) != 3 {
		t.Fatalf("unfiltered = %d entries, want 3 (d4 served, e5 retracted)", len(all))
	}
	if all[0].ID != "a1" || all[1].ID != "b2" || all[2].ID != "c3" {
		t.Fatalf("order = %v, want id-ascending so two runs can be diffed", []string{all[0].ID, all[1].ID, all[2].ID})
	}

	byKind := neverServedMemories(facts, served, "preference", "", 0)
	if len(byKind) != 2 || byKind[0].ID != "a1" || byKind[1].ID != "c3" {
		t.Fatalf("--kind preference = %+v, want a1 and c3", byKind)
	}
	if byKind[0].Category != "preferences" {
		t.Fatalf("category = %q, want preferences", byKind[0].Category)
	}

	byCategory := neverServedMemories(facts, served, "", "architecture", 0)
	if len(byCategory) != 1 || byCategory[0].ID != "b2" {
		t.Fatalf("--category architecture = %+v, want only b2", byCategory)
	}

	if limited := neverServedMemories(facts, served, "", "", 2); len(limited) != 2 {
		t.Fatalf("--limit 2 returned %d entries", len(limited))
	}
}

func TestNeverServedFilterIsCaseInsensitive(t *testing.T) {
	facts := []factRecord{reachFact("a", "closed-negative", []string{"Architecture.data.flow"}, factStatusActive, "x")}
	if got := neverServedMemories(facts, servedSet(), "Closed-Negative", "ARCHITECTURE", 0); len(got) != 1 {
		t.Fatalf("case-insensitive filter returned %d entries, want 1", len(got))
	}
}

// --- honesty guards, through the report builder -----------------------------

func writeReachStore(t *testing.T, brainDir string, facts []factRecord) {
	t.Helper()
	if err := factstore.Write(brainDir, facts); err != nil {
		t.Fatalf("write store: %v", err)
	}
}

func TestVitalityReportSuppressesReachWhenTheLedgerIsUnreadable(t *testing.T) {
	brainDir := t.TempDir()
	writeReachStore(t, brainDir, []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("b", "decision", []string{"architecture.data.flow"}, factStatusActive, "y"),
	})
	// A corrupt rollup leaves only the (here empty) pending log. Reporting
	// "2 memories, 100% never served" would indict the corpus for a broken
	// sidecar, so reach must be withheld entirely.
	rollupPath := filepath.Join(brainDir, filepath.FromSlash(factsVitalityRollupRelPath("main")))
	if err := os.MkdirAll(filepath.Dir(rollupPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(rollupPath, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt rollup: %v", err)
	}

	report, err := buildFactsVitalityReport(brainDir, "main", false, time.Unix(0, 0).UTC(), reachRequest{})
	if err != nil {
		t.Fatalf("build report: %v", err)
	}
	if report.Reach != nil {
		t.Fatalf("reach = %+v, want nil when the ledger did not read", *report.Reach)
	}
	found := false
	for _, w := range report.Warnings {
		if w == "reach not computed: the receipt ledger did not read, and absent receipts would misreport every memory as never served" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no warning explained the missing reach; warnings = %v", report.Warnings)
	}
}

func TestVitalityReportComputesReachFromRealReceipts(t *testing.T) {
	brainDir := t.TempDir()
	writeReachStore(t, brainDir, []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("b", "preference", []string{"preferences.style.rule"}, factStatusActive, "y"),
	})
	if err := appendVitalityEvents(brainDir, "main", []vitalityEvent{{
		Type: vitalityEventServed, FactID: "a", At: time.Unix(10, 0).UTC(), Surface: "recall", Branch: "main",
	}}); err != nil {
		t.Fatalf("append receipt: %v", err)
	}

	report, err := buildFactsVitalityReport(brainDir, "main", false, time.Unix(0, 0).UTC(), reachRequest{list: true})
	if err != nil {
		t.Fatalf("build report: %v", err)
	}
	if report.Reach == nil {
		t.Fatalf("reach was not computed; warnings = %v", report.Warnings)
	}
	if report.Reach.Memories != 2 || report.Reach.Served != 1 || report.Reach.NeverServed != 1 {
		t.Fatalf("reach = %+v, want 2 memories / 1 served / 1 never", *report.Reach)
	}
	if len(report.NeverServed) != 1 || report.NeverServed[0].ID != "b" {
		t.Fatalf("never-served listing = %+v, want only b", report.NeverServed)
	}
}

func TestVitalityNeverServedFiltersRequireTheFlag(t *testing.T) {
	// The guard runs before any store or branch resolution, so a bare Options
	// is enough and the test cannot pass for an unrelated reason.
	opts := Options{Version: "test", Now: func() time.Time { return time.Unix(0, 0).UTC() }}
	if _, _, err := executeSplit(t, newFactsVitalityCommand(opts), "--kind", "preference"); err == nil {
		t.Fatalf("--kind without --never-served must fail: it would silently narrow nothing")
	}
	if _, _, err := executeSplit(t, newFactsVitalityCommand(opts), "--category", "architecture"); err == nil {
		t.Fatalf("--category without --never-served must fail")
	}
}

func TestMemoryReachWithNoReceiptsIsUnmeasuredNotZero(t *testing.T) {
	facts := []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("b", "gotcha", []string{"constraints.io.rule"}, factStatusActive, "y"),
	}
	reach := buildMemoryReach(facts, servedSet(), false, 0)
	if !reach.Unmeasured {
		t.Fatalf("an empty ledger must read as unmeasured, not as 100%% never served")
	}
	if reach.Memories != 2 {
		t.Fatalf("corpus = %d, want 2 — the corpus half is still real", reach.Memories)
	}
	// With one receipt the same corpus IS measured, so the flag tracks the
	// ledger and not the store.
	if measured := buildMemoryReach(facts, servedSet("a"), false, 1); measured.Unmeasured {
		t.Fatalf("a ledger with receipts must not read as unmeasured")
	}
}

func TestVitalityReportTreatsAnAbsentLedgerAsUnmeasured(t *testing.T) {
	brainDir := t.TempDir()
	writeReachStore(t, brainDir, []factRecord{
		reachFact("a", "decision", []string{"architecture.data.flow"}, factStatusActive, "x"),
		reachFact("b", "preference", []string{"preferences.style.rule"}, factStatusActive, "y"),
	})
	// No ledger at all: the state a store lands in straight after the
	// flat-store migration deletes the per-branch receipt copies.
	report, err := buildFactsVitalityReport(brainDir, "main", false, time.Unix(0, 0).UTC(), reachRequest{list: true})
	if err != nil {
		t.Fatalf("build report: %v", err)
	}
	if report.Reach == nil {
		t.Fatalf("reach was not computed; warnings = %v", report.Warnings)
	}
	if !report.Reach.Unmeasured {
		t.Fatalf("reach = %+v, want unmeasured — an absent ledger is not a verdict on the corpus", *report.Reach)
	}
	if len(report.NeverServed) != 0 {
		t.Fatalf("never-served listed %d memories from an empty ledger; that is the whole corpus wearing a verdict", len(report.NeverServed))
	}
	found := false
	for _, w := range report.Warnings {
		if strings.Contains(w, "reach is unmeasured rather than zero") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no warning explained the empty ledger; warnings = %v", report.Warnings)
	}
}
