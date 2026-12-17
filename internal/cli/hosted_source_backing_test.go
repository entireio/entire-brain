package cli

import (
	"testing"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// A distilled fact is an account of a session's transcript. Once the
// checkpoint catalog stops serving that session the brain cannot produce the
// transcript or verify the fact against it, so the fact must not reach the
// shared store. Withholding is reversible: the record stays local and uploads
// if the session is served again. Facts that are not accounts of a transcript
// -- authored and imported -- never claim a session this brain serves, so the
// rule does not apply to them.
func TestSourceBackingHoldsFactsWhoseSessionIsNoLongerServed(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	write := func(t *testing.T, scope string, limit int) string {
		t.Helper()
		brainDir := t.TempDir()
		manifest := exportManifest{
			SchemaVersion: bmanifest.SchemaVersion, GeneratedAt: now, RepoKey: "test/backing", DefaultBranch: "main",
			Sources: &brainSources{Sessions: &sessionSourceManifest{
				GeneratedAt: now, DefaultBranch: "main", Scope: scope, CheckpointLimit: limit,
				Sessions: []exportSession{
					{SessionID: "served-sess", Branch: "main", Agent: "claude", LatestCheckpoint: "cp1", TranscriptPath: "sessions/main/a.jsonl", CreatedAt: now},
				},
				UnavailableSessions: []bmanifest.UnavailableSession{{SessionID: "unreadable-sess", Branch: "main"}},
			}},
		}
		if err := writeBrainManifestAndReadme(brainDir, manifest); err != nil {
			t.Fatal(err)
		}
		return brainDir
	}

	rec := func(origin, sessionID string) factmerge.Record {
		return factmerge.Record{
			ID: "fact:x", Kind: factKindDecision, Text: "t", Branch: "main",
			Origin: origin, Status: factStatusActive, CreatedAt: now, UpdatedAt: now,
			Provenance: []factAnchor{{SessionID: sessionID}},
		}
	}

	for _, tc := range []struct {
		name  string
		rec   factmerge.Record
		scope string
		limit int
		want  bool
	}{
		{"distilled, session served", rec(factstore.OriginDistilled, "served-sess"), exportScopeAll, 0, true},
		{"distilled, session unreadable", rec(factstore.OriginDistilled, "unreadable-sess"), exportScopeAll, 0, false},
		{"distilled, session gone", rec(factstore.OriginDistilled, "deleted-sess"), exportScopeAll, 0, false},
		{"authored, no served session", rec(factstore.OriginAuthored, "deleted-sess"), exportScopeAll, 0, true},
		{"imported, no served session", rec(factstore.OriginImported, "foreign:1"), exportScopeAll, 0, true},
		// A branch-scoped or limited export writes a catalog that leaves out
		// sessions that still exist; judging membership against it would hold
		// most of the store for a reason that is not true.
		{"distilled, gone, branch-scoped catalog", rec(factstore.OriginDistilled, "deleted-sess"), "branch", 0, true},
		{"distilled, gone, checkpoint-limited catalog", rec(factstore.OriginDistilled, "deleted-sess"), exportScopeAll, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backing := newSourceBacking(write(t, tc.scope, tc.limit))
			if got := backing.publishable(tc.rec); got != tc.want {
				t.Fatalf("publishable = %v, want %v", got, tc.want)
			}
			if wantHeld := 0; !tc.want {
				wantHeld = 1
				if backing.held != wantHeld {
					t.Fatalf("held = %d, want %d", backing.held, wantHeld)
				}
			}
		})
	}
}

// A brain with no manifest yet (first connect before any export) cannot say
// what is served. It must not hold everything: fail open here, because the
// commit-containment gate still applies and nothing has been exported to
// contradict.
func TestSourceBackingWithoutAManifestHoldsNothing(t *testing.T) {
	backing := newSourceBacking(t.TempDir())
	rec := factmerge.Record{
		ID: "fact:y", Origin: factstore.OriginDistilled, Status: factStatusActive,
		Provenance: []factAnchor{{SessionID: "anything"}},
	}
	if !backing.publishable(rec) {
		t.Fatal("a brain with no manifest held a record; it cannot judge membership and must fail open")
	}
}
