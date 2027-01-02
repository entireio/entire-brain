//go:build brain_harness

package cli

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

// Root-CLI ranking controls. Recall ranking is shared with other callers, so
// two facts that read almost alike but make different claims must both stay
// reachable at a tight k: reciprocal actor roles, and a conditional approval
// next to the unconditional rule it qualifies. The assertions compare the IDs
// the shipped `recall` command actually returns.
func TestMemoryQualityRankingControls(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	mk := func(text, path string) factRecord {
		paths := normalizeFactPaths([]string{path})
		ts := now.Add(-24 * time.Hour)
		return factRecord{
			ID: factRecordID(text, paths), Paths: paths, Kind: factKindConvention, Text: text,
			Branch: "main", Origin: factstore.OriginDistilled, Status: factStatusActive,
			Provenance: []factAnchor{{SessionID: "syn-control", Commit: "c-control"}},
			CreatedAt:  ts, UpdatedAt: ts,
		}
	}
	gw := mk("Gateway must approve storage writes before release.", "constraints.writes.approval")
	st := mk("Storage must approve gateway writes before release.", "constraints.writes.approval")
	noise := mk("Release notes are published weekly.", "project.release.notes")
	base := mk("Billing deploys require approval from the security reviewer.", "constraints.billing.deploys")
	cond := mk("Billing deploys require approval from the security reviewer when the change is an emergency.", "constraints.billing.deploys")
	noise2 := mk("Billing deploys are announced in the weekly digest.", "project.billing.notes")

	repoDir := t.TempDir()
	env := semanticTestEnv(t, repoDir)
	snapshot := semanticBoundaryFixtureSnapshot()
	setup := mqOptions(repoDir, env, snapshot, "main", now)
	if err := runSemanticIndex(ctx, &cobra.Command{Use: "index"}, setup, semanticIndexOptions{graphBinary: "entire"}, repoDir); err != nil {
		t.Fatalf("index: %v", err)
	}
	storage, err := repoStoragePaths(ctx, setup.Runner, env, repoDir)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}
	if err := factstore.Write(storage.BrainDir, []factRecord{gw, st, noise, base, cond, noise2}); err != nil {
		t.Fatalf("write facts: %v", err)
	}
	if err := updateFactSourceManifest(storage.BrainDir, now); err != nil {
		t.Fatalf("update manifest: %v", err)
	}

	returned := func(query string) map[string]bool {
		out := mqRun(t, mqOptions(repoDir, env, snapshot, "main", now), "recall", query, "--k", "2", "--json")
		var parsed struct {
			Facts []struct {
				ID string `json:"id"`
			} `json:"facts"`
		}
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("decode recall: %v\n%s", err, out)
		}
		ids := map[string]bool{}
		for _, f := range parsed.Facts {
			ids[f.ID] = true
		}
		return ids
	}

	got := returned("which service approves writes before release")
	if !got[gw.ID] || !got[st.ID] {
		t.Errorf("reciprocal actor facts must both be returned at k=2, got %v (gateway=%s storage=%s)", got, gw.ID, st.ID)
	}
	got = returned("billing deploys approval security reviewer")
	if !got[base.ID] || !got[cond.ID] {
		t.Errorf("an additional conditional approval must be returned with its rule at k=2, got %v (rule=%s conditional=%s)", got, base.ID, cond.ID)
	}
}
