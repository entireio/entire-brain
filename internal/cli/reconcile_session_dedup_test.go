package cli

import (
	"context"
	"testing"
	"time"
)

// Fixture texts modeled on COR-2502's field evidence: one session's checkpoint
// re-distillation emits the same learning again with drifted wording, so the
// content-derived fact id never collides and the idempotent upsert cannot
// dedup it.
const (
	sessionDedupStoredText = "A peer cell returns 404 for a missing run even when the placement guard is removed. Cross-cell tests must check the guard message."
	sessionDedupTwinText   = "A peer cell returns 404 for an absent run even when the placement guard is removed. Cross-cell tests must check the guard message and verify the processing primary."
)

func sessionDedupFact(text, session, status string, at time.Time) factRecord {
	f := stagedTestFact(text, []string{"architecture.cells.routing"}, status, at)
	f.Provenance = []factAnchor{{SessionID: session}}
	return f
}

// A candidate that near-matches an ACTIVE fact anchored to the same session is
// a re-extraction of the same transcript, not new knowledge: it must be
// dropped before adjudication, with no agent call and no published copy.
func TestStagedReconcileDropsSameSessionReExtraction(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	stored := sessionDedupFact(sessionDedupStoredText, "session-a", factStatusActive, now.Add(-time.Hour))
	candidate := sessionDedupFact(sessionDedupTwinText, "session-a", factStatusCandidate, now)
	calls := 0
	run := func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		calls++
		return "1 merge 1 0.95", nil
	}
	updated, stats, _ := reconcileStagedCandidates(context.Background(), run, nil, []factRecord{stored, candidate}, ".", time.Minute, 2, now)
	if calls != 0 {
		t.Fatalf("a same-session re-extraction must not cost an agent call, got %d", calls)
	}
	if stats.SessionDupes != 1 {
		t.Fatalf("stats must count the dropped re-extraction: %+v", stats)
	}
	if idx := indexOfFact(updated, candidate.ID); idx >= 0 {
		t.Fatalf("re-extracted twin must not be stored: %+v", updated[idx])
	}
	if idx := indexOfFact(updated, stored.ID); idx < 0 || updated[idx].Status != factStatusActive {
		t.Fatalf("stored fact must stay active: %+v", updated)
	}
}

// The same near-match from a DIFFERENT session is independent evidence, so the
// existing adjudication path must keep handling it (cluster, agent, keep-both).
func TestStagedReconcileKeepsCrossSessionNearMatch(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	stored := sessionDedupFact(sessionDedupStoredText, "session-a", factStatusActive, now.Add(-time.Hour))
	candidate := sessionDedupFact(sessionDedupTwinText, "session-b", factStatusCandidate, now)
	run := func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		return "1 merge 1 0.95", nil
	}
	updated, stats, _ := reconcileStagedCandidates(context.Background(), run, nil, []factRecord{stored, candidate}, ".", time.Minute, 2, now)
	if stats.SessionDupes != 0 || stats.AgentCalls != 1 {
		t.Fatalf("cross-session near-match must still be adjudicated: %+v", stats)
	}
	if idx := indexOfFact(updated, candidate.ID); idx < 0 || updated[idx].Status != factStatusActive {
		t.Fatalf("adjudicated candidate must publish: %+v", updated)
	}
}

// A short same-session candidate whose tokens are all contained in a longer
// stored fact scores 1.0 on the overlap coefficient but is a distinct
// statement (the extractor can split one long fact into smaller ones on a
// later pass). The containment guard must keep it.
func TestStagedReconcileKeepsSameSessionShortSubset(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	stored := sessionDedupFact(sessionDedupStoredText, "session-a", factStatusActive, now.Add(-time.Hour))
	candidate := sessionDedupFact("Cross-cell tests must check the guard message.", "session-a", factStatusCandidate, now)
	run := func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		return "1 merge 1 0.95", nil
	}
	updated, stats, _ := reconcileStagedCandidates(context.Background(), run, nil, []factRecord{stored, candidate}, ".", time.Minute, 2, now)
	if stats.SessionDupes != 0 {
		t.Fatalf("a token-subset statement is not a re-extraction twin: %+v", stats)
	}
	if idx := indexOfFact(updated, candidate.ID); idx < 0 || updated[idx].Status != factStatusActive {
		t.Fatalf("short subset candidate must survive the pass: %+v", updated)
	}
}

// One run can carry the same session twice (an export lists a branchless row
// and a branch row). Their twin candidates must collapse to one before
// adjudication — the newest wording survives — with no agent call.
func TestStagedReconcileCollapsesSameRunSameSessionTwins(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	older := sessionDedupFact(sessionDedupStoredText, "session-a", factStatusCandidate, now.Add(-time.Minute))
	newer := sessionDedupFact(sessionDedupTwinText, "session-a", factStatusCandidate, now)
	calls := 0
	run := func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		calls++
		return "1 merge 1 0.95", nil
	}
	updated, stats, _ := reconcileStagedCandidates(context.Background(), run, nil, []factRecord{older, newer}, ".", time.Minute, 2, now)
	if calls != 0 {
		t.Fatalf("same-run twins must not cost an agent call, got %d", calls)
	}
	if stats.SessionDupes != 1 {
		t.Fatalf("stats must count the collapsed twin: %+v", stats)
	}
	if idx := indexOfFact(updated, older.ID); idx >= 0 {
		t.Fatalf("older twin must be dropped: %+v", updated[idx])
	}
	if idx := indexOfFact(updated, newer.ID); idx < 0 || updated[idx].Status != factStatusActive {
		t.Fatalf("newest twin must publish: %+v", updated)
	}
}

// A candidate re-stating a RETRACTED same-session fact in new words would
// resurrect it under a fresh id; the drop must apply across statuses.
func TestStagedReconcileDoesNotResurrectRetractedSameSessionFact(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	retracted := sessionDedupFact(sessionDedupStoredText, "session-a", factStatusRetracted, now.Add(-time.Hour))
	candidate := sessionDedupFact(sessionDedupTwinText, "session-a", factStatusCandidate, now)
	run := func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		return "1 merge 1 0.95", nil
	}
	updated, stats, _ := reconcileStagedCandidates(context.Background(), run, nil, []factRecord{retracted, candidate}, ".", time.Minute, 2, now)
	if stats.SessionDupes != 1 {
		t.Fatalf("retracted twin must still suppress the re-extraction: %+v", stats)
	}
	if idx := indexOfFact(updated, candidate.ID); idx >= 0 {
		t.Fatalf("re-extraction of a retracted fact must not publish: %+v", updated[idx])
	}
}
