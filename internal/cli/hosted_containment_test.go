package cli

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// containmentRepo builds a repo with three commits: c0 is remote-tracked
// (refs/remotes/origin/main), c1 and c2 exist only locally (c0 -> c1 -> c2).
func containmentRepo(t *testing.T) (repoDir, c0, c1, c2 string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repoDir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.email", "t@example.com")
	run("config", "user.name", "t")
	commit := func(msg string) string {
		run("commit", "--allow-empty", "-q", "-m", msg)
		return run("rev-parse", "HEAD")
	}
	c0 = commit("c0")
	run("update-ref", "refs/remotes/origin/main", c0)
	c1 = commit("c1")
	c2 = commit("c2")
	return repoDir, c0, c1, c2
}

// fakeTokenExecRunner runs real commands (the containment git checks need
// RunWithEnv for the no-lazy-fetch policy) but mints a fake Entire token.
type fakeTokenExecRunner struct{ ExecRunner }

func (fakeTokenExecRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, []byte, error) {
	if name == "entire" {
		return []byte(fakeJWT + "\n"), nil, nil
	}
	return ExecRunner{}.Run(ctx, dir, name, args...)
}

func containmentFact(anchors ...factmerge.Anchor) factmerge.Record {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	rec := hostedSyncAnchoredFact("containment fixture fact", now, anchors...)
	return factmerge.Record(rec)
}

func TestAnchorContainment(t *testing.T) {
	repoDir, c0, c1, c2 := containmentRepo(t)
	ctx := context.Background()

	t.Run("remote-tracked commit publishes", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir, nil)
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c0})) {
			t.Fatal("a commit on refs/remotes must publish")
		}
	})
	t.Run("local-only commit holds", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir, nil)
		if c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c2})) {
			t.Fatal("a commit no remote ref contains must hold")
		}
	})
	t.Run("commit in the pre-push ref list publishes", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir, []string{c2})
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c2})) {
			t.Fatal("a commit being pushed right now must publish")
		}
	})
	t.Run("ancestor of a pushed tip publishes", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir, []string{c2})
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c1})) {
			t.Fatal("an ancestor of a pushed tip must publish")
		}
	})
	t.Run("no commit anchors publish", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir, nil)
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s"})) {
			t.Fatal("a record without commit anchors must publish as before")
		}
	})
	t.Run("one unpushed anchor holds the whole record", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir, nil)
		rec := containmentFact(
			factmerge.Anchor{SessionID: "s", Commit: c0},
			factmerge.Anchor{SessionID: "s2", Commit: c2},
		)
		if c.publishable(ctx, rec) {
			t.Fatal("any unpushed commit anchor must hold the record")
		}
	})
	t.Run("non-hex commit value passes through", func(t *testing.T) {
		// Legacy records can carry junk in the commit field. Containment is
		// about commits the server could try to fetch; junk stays today's
		// problem, not a new hold.
		c := newAnchorContainment(ExecRunner{}, repoDir, nil)
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: "not-a-sha"})) {
			t.Fatal("a non-hex commit value must not hold the record")
		}
	})
	t.Run("git failure holds commit-anchored records only", func(t *testing.T) {
		// Fail closed: without a verdict the record may be an orphan, so it
		// waits for a later event. Records without commit anchors are
		// unaffected.
		c := newAnchorContainment(gitlessRunner{}, repoDir, nil)
		if c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c0})) {
			t.Fatal("an unverifiable commit anchor must hold")
		}
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s"})) {
			t.Fatal("a session-only record must publish even without git")
		}
	})
}

// The harness runner fails git, so a commit anchor cannot be confirmed as
// pushed: the record holds, the rest of the store uploads, and the hold is
// reported. A deliberate hold is not a failed publish — the sync completes.
func TestHostedSyncHoldsUnpushedCommitAnchors(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	held := hostedSyncAnchoredFact("fact on an unpushed commit", now,
		factmerge.Anchor{SessionID: "s", Commit: "630041bf5b7670001df6eaedced9fb99247e6782"})
	free := hostedSyncTestFact("fact without a commit anchor", now)
	fake := &hostedFake{}
	opts, storage, repoDir, baseURL := hostedSyncHarness(t, fake, true)
	if err := factstore.Write(storage.BrainDir, []factRecord{held, free}); err != nil {
		t.Fatal(err)
	}

	var errOut bytes.Buffer
	outcome, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage)
	if err != nil {
		t.Fatal(err)
	}
	if fake.has(held.ID) {
		t.Fatal("a record anchored to an unpushed commit must never leave the machine")
	}
	if !fake.has(free.ID) {
		t.Fatal("records without commit anchors must still upload")
	}
	if outcome.Held != 1 {
		t.Fatalf("outcome must count the held record, got %d", outcome.Held)
	}
	if !strings.Contains(errOut.String(), "held back 1") {
		t.Fatalf("the hold must be reported, got %q", errOut.String())
	}
	if err := checkHostedFactsBinding(storage.BrainDir, "repo1", baseURL); err != nil {
		t.Fatalf("a push that held records still completes the sync: %v", err)
	}
}

// Everything held is an empty publish, not a failure: no upsert happens and
// the sync still completes, exactly like an empty store.
func TestHostedSyncAllHeldIsEmptyPublish(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	held := hostedSyncAnchoredFact("only fact, unpushed commit", now,
		factmerge.Anchor{SessionID: "s", Commit: "630041bf5b7670001df6eaedced9fb99247e6782"})
	fake := &hostedFake{}
	opts, storage, repoDir, baseURL := hostedSyncHarness(t, fake, true)
	if err := factstore.Write(storage.BrainDir, []factRecord{held}); err != nil {
		t.Fatal(err)
	}

	var errOut bytes.Buffer
	outcome, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage)
	if err != nil {
		t.Fatal(err)
	}
	if fake.upsertCount() != 0 {
		t.Fatalf("an all-held store must mean no upsert, got %d calls", fake.upsertCount())
	}
	if outcome.Held != 1 {
		t.Fatalf("outcome must count the held record, got %d", outcome.Held)
	}
	if err := checkHostedFactsBinding(storage.BrainDir, "repo1", baseURL); err != nil {
		t.Fatalf("a deliberate hold must not block the sync marker: %v", err)
	}
}

// Manual `memories sync` applies the same containment and says what it held,
// so a never-pushed branch's memories are visible instead of silently local.
func TestMemoriesSyncReportsHeldMemories(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	held := hostedSyncAnchoredFact("manual fact on an unpushed commit", now,
		factmerge.Anchor{SessionID: "s", Commit: "630041bf5b7670001df6eaedced9fb99247e6782"})
	fake := &hostedFake{}
	f, _ := newHostedSyncCmdFixture(t, fake)
	f.writeFacts(t, "main", []factRecord{held})

	out, err := execute(t, NewRootCommand(f.opts), "memories", "sync")
	if err != nil {
		t.Fatalf("memories sync: %v\n%s", err, out)
	}
	if fake.has(held.ID) {
		t.Fatal("manual sync must also hold records anchored to unpushed commits")
	}
	if !strings.Contains(out, "held back 1") {
		t.Fatalf("the hold must be reported, got %q", out)
	}
}

// With real git behind the runner, a fact anchored to a commit in the
// pre-push ref list uploads during that same push event — the trail
// invariant: memories ride the push that delivers their commits.
func TestHostedSyncPushedTipsPublishSameBeat(t *testing.T) {
	repoDir, _, _, c2 := containmentRepo(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	riding := hostedSyncAnchoredFact("fact on the commit being pushed", now,
		factmerge.Anchor{SessionID: "s", Commit: c2})
	fake := &hostedFake{}
	opts, storage, _, _ := hostedSyncHarness(t, fake, true)
	if err := factstore.Write(storage.BrainDir, []factRecord{riding}); err != nil {
		t.Fatal(err)
	}
	// Git runs for real in the containment repo; token minting stays fake.
	opts.Runner = fakeTokenExecRunner{}

	var errOut bytes.Buffer
	t.Run("held without the tip", func(t *testing.T) {
		outcome, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage)
		if err != nil {
			t.Fatal(err)
		}
		if fake.has(riding.ID) || outcome.Held != 1 {
			t.Fatalf("local-only commit must hold (held=%d)", outcome.Held)
		}
	})
	t.Run("publishes with the tip", func(t *testing.T) {
		outcome, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage, c2)
		if err != nil {
			t.Fatal(err)
		}
		if !fake.has(riding.ID) {
			t.Fatalf("a fact anchored to a pushed tip must upload in the same beat; stderr: %q", errOut.String())
		}
		if outcome.Held != 0 {
			t.Fatalf("nothing must be held, got %d", outcome.Held)
		}
	})
}
