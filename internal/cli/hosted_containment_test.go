package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/entireio/entire-brain/internal/factsync"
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

func TestWaitForOriginTips(t *testing.T) {
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	key := fakeCommandKey("git", "for-each-ref", "--format=%(objectname)", "refs/remotes/origin")
	t.Run("waits for all branches using local refs only", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := &fakeCommandRunner{sequences: map[string][]fakeCommandResponse{
				key: {{stdout: first}, {stdout: first + "\n" + second}},
			}}
			waitForOriginTips(t.Context(), runner, ".", []string{first, second, first, "--bad"})
			if len(runner.calls) != 2 || runner.calls[0].env["GIT_NO_LAZY_FETCH"] != "1" {
				t.Fatalf("expected two local checks, got %+v", runner.calls)
			}
		})
	})
	t.Run("rejection cannot leave a worker waiting forever", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			runner := &fakeCommandRunner{responses: map[string]fakeCommandResponse{key: {stdout: first}}}
			start := time.Now()
			waitForOriginTips(t.Context(), runner, ".", []string{first, second})
			if elapsed := time.Since(start); elapsed != 30*time.Second {
				t.Fatalf("unconfirmed branch waited %v", elapsed)
			}
		})
	})
	t.Run("legacy hook has no tips", func(t *testing.T) {
		runner := &fakeCommandRunner{}
		waitForOriginTips(t.Context(), runner, ".", nil)
		if len(runner.calls) != 0 {
			t.Fatal("legacy push notification must not wait for unknown tips")
		}
	})
}

func TestAnchorContainment(t *testing.T) {
	repoDir, c0, c1, c2 := containmentRepo(t)
	ctx := context.Background()

	t.Run("remote-tracked commit publishes", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir)
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c0})) {
			t.Fatal("a commit on refs/remotes must publish")
		}
	})
	t.Run("local-only commit holds", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir)
		if c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c2})) {
			t.Fatal("a commit no remote ref contains must hold")
		}
	})
	t.Run("a local tip cannot qualify its ancestors", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir)
		for _, commit := range []string{c1, c2} {
			if c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: commit})) {
				t.Fatalf("unconfirmed commit %s must stay local", commit)
			}
		}
	})
	t.Run("no commit anchors publish", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir)
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s"})) {
			t.Fatal("a record without commit anchors must publish as before")
		}
	})
	t.Run("one unpushed anchor holds the whole record", func(t *testing.T) {
		c := newAnchorContainment(ExecRunner{}, repoDir)
		rec := containmentFact(
			factmerge.Anchor{SessionID: "s", Commit: c0},
			factmerge.Anchor{SessionID: "s2", Commit: c2},
		)
		if c.publishable(ctx, rec) {
			t.Fatal("any unpushed commit anchor must hold the record")
		}
	})
	t.Run("fork remote-tracking refs do not qualify", func(t *testing.T) {
		// Same rule as the pushed-tips guard: a commit only a fork remote has
		// never reached the hosted mirror, so it must hold. origin is the
		// primary-remote heuristic on both layers.
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		run("update-ref", "refs/remotes/fork/main", c1)
		t.Cleanup(func() { run("update-ref", "-d", "refs/remotes/fork/main") })
		c := newAnchorContainment(ExecRunner{}, repoDir)
		if c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: c1})) {
			t.Fatal("a commit only a fork remote tracks must hold")
		}
	})
	t.Run("non-active records pass whatever their anchors", func(t *testing.T) {
		// A retirement or supersession must always propagate: holding it would
		// leave the server and teammates serving the active version (trail 3106
		// finding). Non-active records never feed reconciliation, so their
		// anchors cannot cause new grace burns.
		c := newAnchorContainment(ExecRunner{}, repoDir)
		for _, status := range []string{factmerge.StatusRetracted, factmerge.StatusSuperseded} {
			rec := containmentFact(factmerge.Anchor{SessionID: "s", Commit: c2})
			rec.Status = status
			if !c.publishable(ctx, rec) {
				t.Fatalf("a %s record must publish even with an unpushed anchor", status)
			}
		}
	})
	t.Run("non-hex commit value passes through", func(t *testing.T) {
		// Legacy records can carry junk in the commit field. Containment is
		// about commits the server could try to fetch; junk stays today's
		// problem, not a new hold.
		c := newAnchorContainment(ExecRunner{}, repoDir)
		if !c.publishable(ctx, containmentFact(factmerge.Anchor{SessionID: "s", Commit: "not-a-sha"})) {
			t.Fatal("a non-hex commit value must not hold the record")
		}
	})
	t.Run("git failure holds commit-anchored records only", func(t *testing.T) {
		// Fail closed: without a verdict the record may be an orphan, so it
		// waits for a later event. Records without commit anchors are
		// unaffected.
		c := newAnchorContainment(gitlessRunner{}, repoDir)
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

	// A JSON caller must see the hold too: without the count, an all-held
	// store reads exactly like an empty upload.
	jsonOut, err := execute(t, NewRootCommand(f.opts), "memories", "sync", "--json")
	if err != nil {
		t.Fatalf("memories sync --json: %v\n%s", err, jsonOut)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(jsonOut[strings.Index(jsonOut, "{"):]), &payload); err != nil {
		t.Fatalf("unmarshal %q: %v", jsonOut, err)
	}
	if got, ok := payload["held_pending"].(float64); !ok || got != 1 {
		t.Fatalf("held_pending must report the hold, got %v", payload["held_pending"])
	}
}

// A record whose current version already has an upload receipt is Unchanged,
// not held: the server has it, so an unreachable anchor (pruned branch,
// shallow clone) must not keep reporting it as waiting on a push (trail 3106
// finding).
func TestHostedSyncReceiptedRecordsAreNotHeld(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	rec := hostedSyncAnchoredFact("uploaded fact whose branch was pruned", now,
		factmerge.Anchor{SessionID: "s", Commit: "630041bf5b7670001df6eaedced9fb99247e6782"})
	fake := &hostedFake{}
	opts, storage, repoDir, _ := hostedSyncHarness(t, fake, true)
	if err := factstore.Write(storage.BrainDir, []factRecord{rec}); err != nil {
		t.Fatal(err)
	}

	// First upload with containment disabled plants the receipt (the state an
	// older client leaves behind).
	client := &factsync.HTTPServer{BaseURL: mustBindingURL(t, storage.BrainDir), Token: fakeJWT}
	if _, _, _, err := pushHostedFacts(context.Background(), storage, client, "repo1", nil); err != nil {
		t.Fatal(err)
	}
	if !fake.has(rec.ID) {
		t.Fatal("setup: the record must be hosted")
	}

	var errOut bytes.Buffer
	outcome, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Held != 0 {
		t.Fatalf("a receipted record must not count as held, got %d (stderr %q)", outcome.Held, errOut.String())
	}
}

// Teammate facts that arrived through the pull are already hosted: the pull
// plants receipts for them, so later pushes neither re-send nor hold them —
// even when their anchor commits were never fetched here (trail 3106 finding).
func TestHostedSyncPulledFactsGetReceiptsAndAreNotHeld(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	teammate := hostedSyncAnchoredFact("teammate fact from an unfetched commit", now,
		factmerge.Anchor{SessionID: "s1", Commit: "630041bf5b7670001df6eaedced9fb99247e6782"})
	fake := &hostedFake{}
	fake.seed(teammate, "trail-1", "acct-teammate", "teammate")
	opts, storage, repoDir, _ := hostedSyncHarness(t, fake, true)

	var errOut bytes.Buffer
	if _, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage); err != nil {
		t.Fatal(err)
	}
	upsertsAfterPull := fake.upsertCount()

	outcome, err := hostedFactsSyncAndPull(context.Background(), &errOut, opts, repoDir, storage)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Held != 0 {
		t.Fatalf("a pulled fact must not count as held, got %d (stderr %q)", outcome.Held, errOut.String())
	}
	if fake.upsertCount() != upsertsAfterPull {
		t.Fatalf("a pulled fact must not be re-sent, upserts %d -> %d", upsertsAfterPull, fake.upsertCount())
	}
}

func mustBindingURL(t *testing.T, brainDir string) string {
	t.Helper()
	binding := readBindingOrFatal(t, brainDir)
	return binding.BaseURL
}

// A server can reject a push after the local hook has already run.
func TestHostedSyncRequiresOriginConfirmation(t *testing.T) {
	repoDir, _, c1, c2 := containmentRepo(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tip := hostedSyncAnchoredFact("fact on the commit being pushed", now,
		factmerge.Anchor{SessionID: "s", Commit: c2})
	parent := hostedSyncAnchoredFact("fact on an earlier commit", now,
		factmerge.Anchor{SessionID: "s", Commit: c1})
	fake := &hostedFake{}
	opts, storage, _, _ := hostedSyncHarness(t, fake, true)
	if err := factstore.Write(storage.BrainDir, []factRecord{tip, parent}); err != nil {
		t.Fatal(err)
	}
	// Simulate a failed ref listing during the wait. Actual containment
	// checks still use real Git, including the rejected local commits.
	opts.Runner = originListingRunner{}
	var errOut bytes.Buffer
	outcome, err := hostedFactsSyncAndPull(t.Context(), &errOut, opts, repoDir, storage, c2)
	if err != nil {
		t.Fatal(err)
	}
	if fake.has(tip.ID) || fake.has(parent.ID) || outcome.Held != 2 {
		t.Fatalf("pre-push alone must leave both records pending: %+v", outcome)
	}
	// On retry, advance origin only after the worker has started waiting.
	// Skipping the wait would leave both records pending.
	opts.Runner = originListingRunner{beforeList: func() {
		cmd := exec.Command("git", "-C", repoDir, "update-ref", "refs/remotes/origin/main", c2)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("advance origin: %v %s", err, out)
		}
	}}
	outcome, err = hostedFactsSyncAndPull(t.Context(), &errOut, opts, repoDir, storage, c2)
	if err != nil {
		t.Fatal(err)
	}
	if !fake.has(tip.ID) || !fake.has(parent.ID) || outcome.Held != 0 {
		t.Fatalf("confirmed push must deliver both records: %+v, %s", outcome, errOut.String())
	}
}

type originListingRunner struct {
	fakeTokenExecRunner
	beforeList func()
}

func (r originListingRunner) RunWithEnv(ctx context.Context, dir string, env map[string]string, name string, args ...string) ([]byte, []byte, error) {
	if name == "git" && len(args) > 1 && args[0] == "for-each-ref" && args[1] == "--format=%(objectname)" {
		if r.beforeList == nil {
			return nil, nil, stubExitError{code: 1}
		}
		r.beforeList()
	}
	return r.ExecRunner.RunWithEnv(ctx, dir, env, name, args...)
}
