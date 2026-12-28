package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/command/facts"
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
			Provenance: []factAnchor{{SessionID: sessionID, Transcript: "sessions/main/source.jsonl"}},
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
			wantHeld := 0
			if !tc.want {
				wantHeld = 1
			}
			if backing.held != wantHeld {
				t.Fatalf("held = %d, want %d", backing.held, wantHeld)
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
		Provenance: []factAnchor{{SessionID: "anything", Transcript: "sessions/main/source.jsonl"}},
	}
	if !backing.publishable(rec) {
		t.Fatal("a brain with no manifest held a record; it cannot judge membership and must fail open")
	}
}

func TestHostedSourceBackingPreservesPeerAnchorsAndRetirements(t *testing.T) {
	fake := &hostedFake{}
	f, baseURL := newHostedSyncCmdFixture(t, fake)
	f.writeSessions(t, []exportSession{{SessionID: "local", Branch: "main", TranscriptPath: "sessions/main/local.jsonl", CreatedAt: f.now}})
	local := factAnchor{SessionID: "local", Transcript: "sessions/main/local.jsonl", Line: 5, CheckpointID: "old"}
	gone := factAnchor{SessionID: "gone", Transcript: "sessions/main/gone.jsonl"}
	peer := factAnchor{SessionID: "peer"}
	shared := hostedSyncAnchoredFact("mixed sources", f.now, peer, local)
	missing := hostedSyncAnchoredFact("missing local source", f.now, local, gone)
	retracted := hostedSyncAnchoredFact("withdrawn", f.now, gone)
	retracted.Status = factmerge.StatusRetracted
	superseded := hostedSyncAnchoredFact("replaced", f.now, gone)
	superseded.Status = factmerge.StatusSuperseded
	superseded.SupersededBy = shared.ID
	records := []factRecord{shared, missing, retracted, superseded}
	for i := range records {
		records[i].Origin = factstore.OriginDistilled
	}
	f.writeFacts(t, "main", records)
	if got := countHeldMemories(t.Context(), f.opts.Runner, f.repoDir, f.brainDir, baseURL, "repo1"); got != 1 {
		t.Errorf("status held %d, want only the missing local source", got)
	}
	var stderr bytes.Buffer
	result, err := hostedFactsSyncAndPull(t.Context(), &stderr, f.opts, f.repoDir, f.storage)
	if err != nil || result.Held != 1 || !strings.Contains(stderr.String(), "source session") {
		t.Errorf("sync: %+v, %v, %s", result, err, stderr.String())
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, rec := range records {
		i, uploaded := fake.index[rec.ID]
		if want := rec.ID != missing.ID; uploaded != want {
			t.Errorf("unexpected upload decision for %q", rec.Text)
		}
		if uploaded && fake.items[i].Record.Status != rec.Status {
			t.Errorf("wrong uploaded status for %q: want %q", rec.Text, rec.Status)
		}
	}
	if i, ok := fake.index[shared.ID]; ok {
		anchors := fake.items[i].Record.Provenance
		if len(anchors) != 2 || anchors[0].SessionID != "peer" || anchors[1].SessionID != "local" || anchors[1].Transcript != "" || anchors[1].Line != 0 {
			t.Errorf("unexpected shared provenance: %+v", anchors)
		}
	}
}

func TestMemoriesSyncRetriesUnavailableSource(t *testing.T) {
	fake := &hostedFake{}
	f, baseURL := newHostedSyncCmdFixture(t, fake)
	session := exportSession{SessionID: "recover", Branch: "main", TranscriptPath: "sessions/main/recover.jsonl", CreatedAt: f.now}
	rec := hostedSyncAnchoredFact("recovered memory", f.now, factAnchor{SessionID: session.SessionID, Transcript: session.TranscriptPath})
	rec.Origin = factstore.OriginDistilled
	f.writeSessions(t, []exportSession{{SessionID: "other", Branch: "main", TranscriptPath: "sessions/main/other.jsonl", CreatedAt: f.now}})
	f.writeFacts(t, "main", []factRecord{rec})
	out, err := execute(t, NewRootCommand(f.opts), "memories", "sync", "--json")
	if err != nil || !strings.Contains(out, "source session") || fake.upsertCount() != 0 {
		t.Fatalf("missing source: %v, %s", err, out)
	}
	var result struct {
		Held int `json:"held_pending"`
	}
	start := strings.Index(out, "{")
	if start < 0 {
		t.Fatalf("missing JSON result: %s", out)
	}
	if err := json.Unmarshal([]byte(out[start:]), &result); err != nil || result.Held != 1 {
		t.Fatalf("expected one held memory: %v, %s", err, out)
	}
	f.writeSessions(t, []exportSession{session})
	if _, err := execute(t, NewRootCommand(f.opts), "memories", "sync"); err != nil || !fake.has(rec.ID) {
		t.Fatalf("recovered source did not upload: %v", err)
	}
	f.writeSessions(t, []exportSession{{SessionID: "other", Branch: "main", TranscriptPath: "sessions/main/other.jsonl", CreatedAt: f.now}})
	if got := countHeldMemories(t.Context(), f.opts.Runner, f.repoDir, f.brainDir, baseURL, "repo1"); got != 0 {
		t.Errorf("status counted %d receipted records", got)
	}
	if _, err := execute(t, NewRootCommand(f.opts), "memories", "sync"); err != nil || fake.upsertCount() != 1 {
		t.Fatalf("expected exactly one upload: %v, calls %d", err, fake.upsertCount())
	}
}

func TestSourceBackingAllowsExplicitRememberAfterDistillation(t *testing.T) {
	for _, session := range []string{"", "new-session"} {
		t.Run("session="+session, func(t *testing.T) {
			fake := &hostedFake{}
			f, _ := newHostedSyncCmdFixture(t, fake)
			f.writeSessions(t, []exportSession{{SessionID: "other", Branch: "main", TranscriptPath: "sessions/main/other.jsonl", CreatedAt: f.now}})
			rec := hostedSyncAnchoredFact("Keep the local source for each upload.", f.now, factAnchor{SessionID: "gone", Transcript: "sessions/main/gone.jsonl"})
			rec.Origin = factstore.OriginDistilled
			f.writeFacts(t, "main", []factRecord{rec})
			t.Setenv(facts.RememberSessionEnv, session)
			f.runner.responses[fakeCommandKey("git", "rev-parse", "--verify", "main^{commit}")] = fakeCommandResponse{stdout: entityFixtureCommitA + "\n"}
			if out, err := execute(t, NewRootCommand(f.opts), "remember", "--branch", "main", "--path", rec.Paths[0], rec.Text); err != nil {
				t.Fatalf("remember: %v, %s", err, out)
			}
			stored, err := factstore.Load(f.brainDir)
			if err != nil || len(stored) != 1 || stored[0].Origin != factstore.OriginDistilled || len(stored[0].Provenance) != 2 {
				t.Fatalf("expected one re-remembered distilled record, got %+v, %v", stored, err)
			}
			commit := stored[0].Provenance[1].Commit
			if commit != entityFixtureCommitA || stored[0].Provenance[1].SessionID != session {
				t.Fatalf("unexpected remember anchor: %+v", stored[0].Provenance[1])
			}
			if out, err := execute(t, NewRootCommand(f.opts), "memories", "sync"); err != nil || fake.has(rec.ID) || !strings.Contains(out, "anchor commit") {
				t.Errorf("unconfirmed commit must still hold the record: %v, %s", err, out)
			}
			f.runner.responses[fakeCommandKey("git", "cat-file", "-e", commit+"^{commit}")] = fakeCommandResponse{}
			f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", "--contains", commit, "refs/remotes/origin")] = fakeCommandResponse{stdout: "refs/remotes/origin/main\n"}
			if out, err := execute(t, NewRootCommand(f.opts), "memories", "sync"); err != nil || !fake.has(rec.ID) {
				t.Fatalf("explicit assertion did not upload after origin confirmation: %v, %s", err, out)
			}
		})
	}
}
