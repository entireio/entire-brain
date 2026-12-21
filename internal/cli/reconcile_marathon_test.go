package cli

import (
	"context"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// COR-2502's marathon, at the reconcile layer: one 33-hour session re-distilled
// at 4 checkpoints emitted the same learning 4 times with drifted wording
// ("a missing run" / "an absent run" / appended clauses), each copy under a
// fresh content-derived id. Replay the drift sequence: after the first copy is
// stored, every later checkpoint's re-wording must be dropped — no agent call,
// and the store holds ONE copy of the learning throughout.
func TestStagedReconcileSuppressesMarathonParaphraseSequence(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	wordings := []string{
		"A peer cell returns 404 for a missing run even when the placement guard is removed. Cross-cell tests must check the guard message.",
		"A peer cell returns 404 for an absent run even when the placement guard is removed. Cross-cell tests must check the guard message and verify the processing primary.",
		"A peer cell returns 404 for a missing run even when the placement guard is disabled. Cross-cell tests must check the guard message and check the processing primary first.",
		"A peer cell returns 404 for a missing run even when the placement guard is removed. Cross-cell tests must assert the guard message.",
	}
	marathonFact := func(text string, at time.Time, status string) factRecord {
		f := factRecord{
			ID:        factRecordID(text, []string{"architecture.cells.routing"}),
			Text:      text,
			Paths:     []string{"architecture.cells.routing"},
			Status:    status,
			Branch:    "main",
			Origin:    factstore.OriginDistilled,
			CreatedAt: at,
			UpdatedAt: at,
		}
		f.Provenance = []factAnchor{{SessionID: "marathon-session"}}
		return f
	}

	calls := 0
	run := func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		calls++
		return "1 merge 1 0.95", nil
	}

	store := []factRecord{marathonFact(wordings[0], now, factStatusActive)}
	for checkpoint, text := range wordings[1:] {
		at := now.Add(time.Duration(checkpoint+1) * time.Hour)
		staged := append(append([]factRecord(nil), store...), marathonFact(text, at, factStatusCandidate))
		updated, stats, _ := reconcileStagedCandidates(context.Background(), run, nil, staged, ".", time.Minute, 2, at)
		if stats.SessionDupes != 1 {
			t.Fatalf("checkpoint %d: re-worded copy must be dropped, stats %+v", checkpoint+2, stats)
		}
		store = updated
		active := 0
		for _, f := range store {
			if f.Status == factStatusActive {
				active++
			}
		}
		if active != 1 {
			t.Fatalf("checkpoint %d: store must keep ONE copy of the learning, got %d active facts", checkpoint+2, active)
		}
	}
	if calls != 0 {
		t.Fatalf("the marathon's re-wordings must cost zero agent calls, got %d", calls)
	}
}
