package cli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/command/facts"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/entireio/entire-brain/internal/factsync"
)

// entityFixtureCaptureB is when writeLocalCheckpoints captures checkpoint B of
// entityFixtureSession, taken from the fixture itself so the boundary tests
// cannot drift from it.
var entityFixtureCaptureB = func() time.Time {
	captured, err := time.Parse(time.RFC3339, entityFixtureCommits[1].at)
	if err != nil {
		panic(err)
	}
	return captured
}()

func TestRememberResolvesOnlyCallerSession(t *testing.T) {
	for _, resolution := range []string{"caller-env", "ancestry", "worktree", "other-worktree", "caller-ambiguous", "", "future-resolution"} {
		t.Run(resolution, func(t *testing.T) {
			t.Setenv(facts.RememberSessionEnv, "")
			fixture := newEntityIndexFixture(t)
			fixture.runner.responses[fakeCommandKey("entire", "session", "current", "--json")] = fakeCommandResponse{stdout: fmt.Sprintf(`{"session_id":"s1","resolution":%q,"last_checkpoint_id":"old-checkpoint"}`, resolution)}
			fixture.run(t, "remember", "--path", "architecture.data.flow", "The caller session is the memory source.")
			records, err := factstore.Load(fixture.storage.BrainDir)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if resolution == "caller-env" || resolution == "ancestry" {
				want = "s1"
			}
			if got := records[0].Provenance[0]; got.SessionID != want || got.CheckpointID != "" {
				t.Fatalf("anchor=%+v want session=%q and no previous checkpoint", got, want)
			}
			if got := records[0].Provenance[0]; got.SessionID != "" && !got.AddedAt.Equal(fixture.opts.Now()) {
				t.Fatalf("session anchor AddedAt=%v want %v", got.AddedAt, fixture.opts.Now())
			}
		})
	}
}

// scriptCheckpointLinking gives the fixture everything linking needs beyond
// writeLocalCheckpoints: the snapshot discovery commands and the resolver's
// checkpoint-to-commit mapping for checkpoint B on main.
func scriptCheckpointLinking(f *entityIndexFixture) {
	f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", checkpointRefPrefix)] = fakeCommandResponse{}
	f.runner.responses[fakeCommandKey("git", "config", "--get-regexp", `^remote\..*\.promisor$`)] = fakeCommandResponse{err: stubExitError{code: 1}}
	f.runner.responses[fakeCommandKey("git", "log", "--all", "--format=%H%x00%cI%x00%B%x1e", "--grep", "Entire-Checkpoint:")] = fakeCommandResponse{stdout: entityFixtureCommits[1].sha + gitLogFieldSeparator + entityFixtureCommits[1].at + gitLogFieldSeparator + entityFixtureMessage(1) + gitLogRecordSeparator}
	f.runner.responses[fakeCommandKey("git", "rev-list", "main")] = fakeCommandResponse{stdout: entityFixtureCommitB + "\n"}
	scriptPushedCommit(f, entityFixtureCommitA)
	scriptPushedCommit(f, entityFixtureCommitB)
}

// scriptPushedCommit makes upload containment (COR-2435) see the commit as
// remote-tracked, so anchored facts stay publishable in fixtures that predate
// the containment gate.
func scriptPushedCommit(f *entityIndexFixture, commit string) {
	f.runner.responses[fakeCommandKey("git", "cat-file", "-e", commit+"^{commit}")] = fakeCommandResponse{}
	f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", "--contains", commit, "refs/remotes/origin")] = fakeCommandResponse{stdout: "refs/remotes/origin/main\n"}
}

func TestRememberCheckpointUploadRoundTrip(t *testing.T) {
	for _, mode := range []string{"checkpoint", "manual"} {
		t.Run(mode, func(t *testing.T) {
			f := newEntityIndexFixture(t)
			original := hostedSyncAnchoredFact("A memory created before capture", entityFixtureCaptureB.Add(-time.Hour), factmerge.Anchor{SessionID: entityFixtureSession})
			equal := hostedSyncAnchoredFact("A memory created at the capture instant", entityFixtureCaptureB, factmerge.Anchor{SessionID: entityFixtureSession})
			late := hostedSyncAnchoredFact("A memory created after every capture", f.opts.Now(), factmerge.Anchor{SessionID: entityFixtureSession})
			other := hostedSyncAnchoredFact("Another session's pending memory", entityFixtureCaptureB.Add(-time.Hour), factmerge.Anchor{SessionID: "other-session"})
			noSession := hostedSyncAnchoredFact("A terminal note without a session", f.opts.Now(), factmerge.Anchor{Commit: entityFixtureCommitA})
			if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{original, equal, late, other, noSession}); err != nil {
				t.Fatal(err)
			}
			fake := &hostedFake{}
			server := newHostedFakeServer(t, fake)
			client := &factsync.HTTPServer{BaseURL: server.URL, Token: fakeJWT}
			// Upload before capture. Later provenance must produce a new upload version.
			if _, _, _, err := pushHostedFacts(context.Background(), f.storage, client, "repo1", nil); err != nil {
				t.Fatal(err)
			}
			f.writeLocalCheckpoints(t)
			scriptCheckpointLinking(f)
			if err := brainstore.WriteHostedRepoBinding(f.storage.BrainDir, brainstore.HostedRepoBinding{RepoID: "repo1", BaseURL: server.URL}); err != nil {
				t.Fatal(err)
			}
			f.runner.responses[fakeCommandKey("entire", "auth", "token")] = fakeCommandResponse{stdout: fakeJWT}
			oldWork, oldWorker := memoryPushWorkLaunch, memoryWorkerLaunch
			t.Cleanup(func() { memoryPushWorkLaunch, memoryWorkerLaunch = oldWork, oldWorker })
			memoryWorkerLaunch = func(string) error { return nil }
			memoryPushWorkLaunch = func(repoDir, branch string, _, _ string) error {
				_, err := execute(t, newMemoryPushWorkCommand(f.opts), "--branch", branch)
				return err
			}
			var syncOut string
			if mode == "checkpoint" {
				f.run(t, "memory", "notify", "--event", "checkpoint", "--session", "upload-trigger-session", "--branch", "main")
				if fake.upsertCount() != 1 {
					t.Fatal("checkpoint uploaded a memory before push")
				}
				f.run(t, "memory", "notify", "--event", "push", "--branch", "main")
			} else {
				syncOut, _ = f.run(t, "memories", "sync")
			}
			for _, rec := range []factmerge.Record{original, equal} {
				got := fake.items[fake.index[rec.ID]].Record
				if len(got.Provenance) != 2 || got.Provenance[1].CheckpointID != entityFixtureCkptB || got.Provenance[1].SessionID != entityFixtureSession || got.Provenance[1].Commit != entityFixtureCommitB {
					t.Fatalf("uploaded links for %q = %+v", rec.Text, got.Provenance)
				}
				if !reflect.DeepEqual(got.Provenance[0], rec.Provenance[0]) {
					t.Fatal("original anchor changed")
				}
			}
			for _, rec := range []factmerge.Record{late, other, noSession} {
				if !reflect.DeepEqual(fake.items[fake.index[rec.ID]].Record.Provenance, rec.Provenance) {
					t.Fatalf("unrelated memory linked: %q %+v", rec.Text, fake.items[fake.index[rec.ID]].Record.Provenance)
				}
			}
			if mode == "manual" && !strings.Contains(syncOut, "without checkpoint links: 2") {
				t.Fatalf("pending provenance not reported, stdout=%q", syncOut)
			}
			// A repeated pass adds nothing and a repeated push uploads nothing.
			if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
				t.Fatal(err)
			}
			stored, err := factstore.Load(f.storage.BrainDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range stored {
				if len(rec.Provenance) > 2 {
					t.Fatalf("duplicate links: %q %+v", rec.Text, rec.Provenance)
				}
			}
			if _, _, _, err := pushHostedFacts(context.Background(), f.storage, client, "repo1", nil); err != nil {
				t.Fatal(err)
			}
			if fake.upsertCount() != 2 {
				t.Fatalf("repeated upload not idempotent: %d", fake.upsertCount())
			}
		})
	}
}

func TestRememberCheckpointPartialSessionLinks(t *testing.T) {
	f := newEntityIndexFixture(t)
	f.writeLocalCheckpoints(t)
	scriptCheckpointLinking(f)
	rec := hostedSyncAnchoredFact("A memory remembered in two sessions", entityFixtureCaptureB.Add(-time.Hour),
		factmerge.Anchor{SessionID: entityFixtureSession},
		factmerge.Anchor{SessionID: "elsewhere", CheckpointID: "cp-x"})
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{rec}); err != nil {
		t.Fatal(err)
	}
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	stored, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	want := append(rec.Provenance, factmerge.Anchor{SessionID: entityFixtureSession, CheckpointID: entityFixtureCkptB, Commit: entityFixtureCommitB})
	if !reflect.DeepEqual(stored[0].Provenance, want) {
		t.Fatalf("links=%+v want %+v", stored[0].Provenance, want)
	}
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	again, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again[0].Provenance, want) {
		t.Fatalf("second pass changed links: %+v", again[0].Provenance)
	}
}

func TestRememberCheckpointRespectsAnchorAddedAt(t *testing.T) {
	f := newEntityIndexFixture(t)
	f.writeLocalCheckpoints(t)
	scriptCheckpointLinking(f)
	// Re-remembered in this session after checkpoint B's capture: B predates
	// the remember, so it is not evidence of it and must not be linked.
	rec := hostedSyncAnchoredFact("A memory re-remembered after capture", entityFixtureCaptureB.Add(-2*time.Hour),
		factmerge.Anchor{SessionID: entityFixtureSession, AddedAt: entityFixtureCaptureB.Add(time.Hour)})
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{rec}); err != nil {
		t.Fatal(err)
	}
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	stored, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored[0].Provenance, rec.Provenance) {
		t.Fatalf("linked a checkpoint captured before the anchor was added: %+v", stored[0].Provenance)
	}
}

func TestRememberCheckpointLinksRememberAnchorOnDistilledRecord(t *testing.T) {
	f := newEntityIndexFixture(t)
	f.writeLocalCheckpoints(t)
	scriptCheckpointLinking(f)
	// Re-remembering a distilled memory adds a session anchor but keeps the
	// distilled origin. The AddedAt stamp marks it as a remember receipt, so it
	// links like any authored anchor.
	rec := hostedSyncAnchoredFact("A distilled memory re-remembered by hand", entityFixtureCaptureB.Add(-time.Hour),
		factmerge.Anchor{SessionID: "distill-source", CheckpointID: "cp-distill"},
		factmerge.Anchor{SessionID: entityFixtureSession, AddedAt: entityFixtureCaptureB.Add(-time.Hour)})
	rec.Origin = factstore.OriginDistilled
	// A distilled session anchor without AddedAt is distillation provenance,
	// not a remember receipt: it must stay out of linking and pending counts.
	legacy := hostedSyncAnchoredFact("A distilled memory with plain session provenance", entityFixtureCaptureB.Add(-time.Hour),
		factmerge.Anchor{SessionID: entityFixtureSession})
	legacy.Origin = factstore.OriginDistilled
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{rec, legacy}); err != nil {
		t.Fatal(err)
	}
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	stored, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]factmerge.Record{}
	for _, r := range stored {
		byID[r.ID] = r
	}
	want := append(rec.Provenance, factmerge.Anchor{SessionID: entityFixtureSession, CheckpointID: entityFixtureCkptB, Commit: entityFixtureCommitB})
	if !reflect.DeepEqual(byID[rec.ID].Provenance, want) {
		t.Fatalf("re-remembered distilled links=%+v want %+v", byID[rec.ID].Provenance, want)
	}
	if !reflect.DeepEqual(byID[legacy.ID], legacy) {
		t.Fatalf("legacy distilled record changed: %+v", byID[legacy.ID])
	}
	if n := len(pendingRememberSessions(legacy)); n != 0 {
		t.Fatalf("legacy distilled record counted pending: %d", n)
	}
}

// scriptLinkScanTips scripts the two cheap tip reads the no-match marker
// fingerprints: the per-checkpoint ref listing and the v1 branch tip.
func scriptLinkScanTips(f *entityIndexFixture) {
	f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)%00%(objectname)", checkpointRefPrefix)] = fakeCommandResponse{stdout: checkpointRefPrefix + "01/" + entityFixtureCkptA + "\x00aaaa\n"}
	f.runner.responses[fakeCommandKey("git", "rev-parse", "--verify", v1MainRef)] = fakeCommandResponse{stdout: "v1tip\n"}
}

func (f *entityIndexFixture) gitCallsSince(start int, sub string) int {
	count := 0
	for _, call := range f.runner.calls[start:] {
		if call.name == "git" && strings.Contains(strings.Join(call.args, " "), sub) {
			count++
		}
	}
	return count
}

func TestRememberCheckpointSkipsRescanWhenNothingChanged(t *testing.T) {
	f := newEntityIndexFixture(t)
	f.writeLocalCheckpoints(t)
	scriptCheckpointLinking(f)
	scriptLinkScanTips(f)
	stuck := hostedSyncAnchoredFact("A memory whose capture never happened here", f.opts.Now(), factmerge.Anchor{SessionID: entityFixtureSession})
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{stuck}); err != nil {
		t.Fatal(err)
	}
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	if f.gitCallsSince(0, "ls-tree") == 0 {
		t.Fatal("first pass must scan the snapshot")
	}
	calls := len(f.runner.calls)
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	if n := f.gitCallsSince(calls, "ls-tree"); n != 0 {
		t.Fatalf("unchanged state rescanned the snapshot (%d ls-tree calls)", n)
	}
	// A fetched teammate checkpoint moves a remote-tracking aggregate tip the
	// snapshot reader consults, so the next pass scans again.
	f.runner.responses[fakeCommandKey("git", "rev-parse", "--verify", "refs/remotes/origin/entire/checkpoints/v1")] = fakeCommandResponse{stdout: "fetched-tip\n"}
	calls = len(f.runner.calls)
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	if f.gitCallsSince(calls, "ls-tree") == 0 {
		t.Fatal("fetched remote-tracking checkpoint ref must rescan")
	}
	// A new capture changes the ref listing, so the next pass scans again.
	f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)%00%(objectname)", checkpointRefPrefix)] = fakeCommandResponse{stdout: checkpointRefPrefix + "01/" + entityFixtureCkptA + "\x00aaaa\n" + checkpointRefPrefix + "03/" + entityFixtureCkptB + "\x00bbbb\n"}
	calls = len(f.runner.calls)
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	if f.gitCallsSince(calls, "ls-tree") == 0 {
		t.Fatal("changed checkpoint refs must rescan")
	}
	// A new pending memory changes the floors, so the next pass scans again.
	fresh := hostedSyncAnchoredFact("Another pending memory", f.opts.Now(), factmerge.Anchor{SessionID: "fresh-session"})
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{stuck, fresh}); err != nil {
		t.Fatal(err)
	}
	calls = len(f.runner.calls)
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	if f.gitCallsSince(calls, "ls-tree") == 0 {
		t.Fatal("changed pending floors must rescan")
	}
}

func TestRememberCheckpointDoesNotOverwriteConcurrentChange(t *testing.T) {
	f := newEntityIndexFixture(t)
	rec := hostedSyncTestFact("A concurrent retirement must survive", f.opts.Now())
	rec.Origin = factstore.OriginAuthored
	rec.Provenance = []factmerge.Anchor{{SessionID: "s1"}}
	changed := rec
	changed.Status = factmerge.StatusRetracted
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{changed}); err != nil {
		t.Fatal(err)
	}
	if err := saveRememberedCheckpoints(context.Background(), f.opts, f.storage.BrainDir, []factmerge.Record{rec}, map[string][]factmerge.Anchor{rec.ID: {{SessionID: "s1", CheckpointID: "cp1"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got[0], changed) {
		t.Fatalf("concurrent change lost: %+v", got)
	}
}

func TestRememberCheckpointUnavailableSnapshotStaysPending(t *testing.T) {
	f := newEntityIndexFixture(t)
	// No local checkpoint store at all: the catalog is empty, the snapshot is
	// unavailable, and linking must wait without failing the sync.
	scriptCheckpointLinking(f)
	f.runner.responses[fakeCommandKey("git", "ls-tree", "-r", "--name-only", v1MainRef)] = fakeCommandResponse{err: stubExitError{code: 128}}
	rec := hostedSyncAnchoredFact("A pending memory", entityFixtureCaptureB.Add(-time.Hour), factmerge.Anchor{SessionID: entityFixtureSession})
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{rec}); err != nil {
		t.Fatal(err)
	}
	if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
		t.Fatal(err)
	}
	stored, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, []factmerge.Record{rec}) {
		t.Fatalf("invented link while unavailable: %+v", stored)
	}
}

func TestRememberCallerLookupUnavailableKeepsMemory(t *testing.T) {
	t.Setenv(facts.RememberSessionEnv, "")
	f := newEntityIndexFixture(t)
	f.runner.responses[fakeCommandKey("entire", "session", "current", "--json")] = fakeCommandResponse{err: errors.New("old host or no captured session")}
	f.run(t, "remember", "--path", "architecture.data.flow", "Manual notes remain supported.")
	records, err := factstore.Load(f.storage.BrainDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%v err=%v", records, err)
	}
	if records[0].Provenance[0].SessionID != "" {
		t.Fatal("invented session")
	}
}

// A later correction must survive even when the session, topic and path
// are identical. Saving twice and pushing twice must not duplicate it.
func TestRememberCorrectionWaitsForNextPush(t *testing.T) {
	f := newEntityIndexFixture(t)
	fake := &hostedFake{}
	server := newHostedFakeServer(t, fake)
	if err := brainstore.WriteHostedRepoBinding(f.storage.BrainDir, brainstore.HostedRepoBinding{RepoID: "repo1", BaseURL: server.URL}); err != nil {
		t.Fatal(err)
	}
	f.runner.responses[fakeCommandKey("entire", "auth", "token")] = fakeCommandResponse{stdout: fakeJWT}
	scriptCheckpointLinking(f)
	old := memoryPushWorkLaunch
	t.Cleanup(func() { memoryPushWorkLaunch = old })
	memoryPushWorkLaunch = func(_, branch, _, _ string) error {
		_, err := execute(t, newMemoryPushWorkCommand(f.opts), "--branch", branch)
		return err
	}
	push := func() { f.run(t, "memory", "notify", "--event", "push", "--branch", "main") }
	for i, code := range []string{"404", "403"} {
		text := "A peer cell returns " + code + " for a missing run."
		for range 2 {
			f.run(t, "remember", "--session", entityFixtureSession, "--path", "project.testing.cells", text)
		}
		stored, err := factstore.Load(f.storage.BrainDir)
		if err != nil || len(stored) != i+1 || fake.upsertCount() != i {
			t.Fatalf("code=%s local=%d uploads=%d err=%v", code, len(stored), fake.upsertCount(), err)
		}
		push()
		push()
		if fake.upsertCount() != i+1 {
			t.Fatalf("code=%s uploads=%d", code, fake.upsertCount())
		}
		for _, record := range stored {
			if !fake.has(record.ID) {
				t.Errorf("missing %q", record.Text)
			}
		}
	}
}
