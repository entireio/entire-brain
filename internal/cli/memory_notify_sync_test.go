package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

type gitlessRunner struct{}

func (gitlessRunner) Run(context.Context, string, string, ...string) ([]byte, []byte, error) {
	return nil, nil, errors.New("no git here")
}

func captureNotifyHostedSync(t *testing.T) *int {
	calls, _ := captureNotifyHostedSyncTips(t)
	return calls
}

func captureNotifyHostedSyncTips(t *testing.T) (*int, *[][]string) {
	t.Helper()
	original := notifyHostedFactsSync
	t.Cleanup(func() { notifyHostedFactsSync = original })
	calls := 0
	var tips [][]string
	notifyHostedFactsSync = func(_ context.Context, _ io.Writer, _ Options, _ string, _ repoStorage, pushedTips ...string) (hostedSyncOutcome, error) {
		calls++
		tips = append(tips, pushedTips)
		return hostedSyncOutcome{Attempted: true, PullSucceeded: true}, nil
	}
	return &calls, &tips
}

func notifySyncHarness(t *testing.T, now *time.Time) (Options, repoStorage) {
	t.Helper()
	brainDir := t.TempDir()
	if err := os.MkdirAll(brainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := Options{Version: "test", Now: func() time.Time { return *now }}
	return opts, repoStorage{Key: "test/repo", BrainDir: brainDir}
}

// The store is repo-wide: one sync covers every branch's records, whatever
// branch the hint named.
func TestPushHintRunsOneRepoWideSync(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	opts, storage := notifySyncHarness(t, &now)
	calls := captureNotifyHostedSync(t)

	if !syncHostedMemoriesOnEvent(context.Background(), io.Discard, opts, t.TempDir(), storage, "feat-x") {
		t.Fatal("first push hint must sync")
	}
	if *calls != 1 {
		t.Fatalf("expected one repo-wide sync, got %d", *calls)
	}
}

// A recorded no-access pause (COR-2279) bails before the throttle claim, like
// an opt-out: the push beat must not spend a sync slot — or a server round
// trip — on a repo the server already denied.
func TestPushHintSkipsPausedRepo(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	opts, storage := notifySyncHarness(t, &now)
	calls := captureNotifyHostedSync(t)
	if err := brainstore.WriteHostedRepoBinding(storage.BrainDir, brainstore.HostedRepoBinding{
		RepoID: "repo1", BaseURL: "https://cell.example", NoAccessUntil: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if syncHostedMemoriesOnEvent(context.Background(), io.Discard, opts, t.TempDir(), storage, "feat-x") {
		t.Fatal("a paused repo must not sync on a push hint")
	}
	if *calls != 0 {
		t.Fatalf("expected no sync calls, got %d", *calls)
	}
}

func TestPushHintDoesNotSuppressCompletionAtSameTime(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	opts, storage := notifySyncHarness(t, &now)
	calls := captureNotifyHostedSync(t)
	for i := 0; i < 2; i++ {
		if !syncHostedMemoriesOnEvent(context.Background(), io.Discard, opts, t.TempDir(), storage, "main") {
			t.Fatal("event was suppressed")
		}
	}
	if *calls != 2 {
		t.Fatalf("calls=%d", *calls)
	}
}

func TestPushHintSyncsWithoutABranchHint(t *testing.T) {
	// No git repository behind repoDir: the sync is repo-wide, so a missing
	// branch hint changes nothing.
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	opts, storage := notifySyncHarness(t, &now)
	opts.Runner = gitlessRunner{}
	calls := captureNotifyHostedSync(t)

	if !syncHostedMemoriesOnEvent(context.Background(), io.Discard, opts, t.TempDir(), storage, "") {
		t.Fatal("hint without a branch must still sync")
	}
	if *calls != 1 {
		t.Fatalf("expected one sync, got %d", *calls)
	}
}

func TestNotifyCommandDispatchesPushWorkDetached(t *testing.T) {
	opts, _ := memoryAdminCommandFixture(t)
	originalLaunch := memoryWorkerLaunch
	memoryWorkerLaunch = func(string) error { return nil }
	t.Cleanup(func() { memoryWorkerLaunch = originalLaunch })
	originalWork := memoryPushWorkLaunch
	t.Cleanup(func() { memoryPushWorkLaunch = originalWork })
	var launches []string
	memoryPushWorkLaunch = func(_ string, branch string, _, _ string) error {
		launches = append(launches, branch)
		return nil
	}

	for _, event := range []string{"session_start", "session_end"} {
		if _, err := execute(t, newMemoryNotifyCommand(opts), "--event", event, "--session", "s1"); err != nil {
			t.Fatal(err)
		}
	}
	if len(launches) != 0 {
		t.Fatalf("session lifecycle events must not dispatch upload work, got %v", launches)
	}
	if _, err := execute(t, newMemoryNotifyCommand(opts), "--event", "checkpoint", "--session", "s1", "--branch", "feat-x"); err != nil {
		t.Fatal(err)
	}
	if len(launches) != 1 || launches[0] != "feat-x" {
		t.Fatalf("checkpoint launches=%v", launches)
	}
	launches = nil
	out, err := execute(t, newMemoryNotifyCommand(opts), "--event", "push", "--branch", "feat-x")
	if err != nil {
		t.Fatal(err)
	}
	if len(launches) != 1 || launches[0] != "feat-x" {
		t.Fatalf("push must dispatch the hinted branch, got %v", launches)
	}
	if !strings.Contains(out, "dispatched push upload") {
		t.Fatalf("push output = %q", out)
	}
}

// The hook passes the pre-push ref list's local SHAs and the remote URL;
// notify forwards both to the detached push-work child so facts anchored to
// the pushed commits upload in this same beat (COR-2435).
func TestNotifyCommandForwardsPushedTips(t *testing.T) {
	opts, _ := memoryAdminCommandFixture(t)
	originalWork := memoryPushWorkLaunch
	t.Cleanup(func() { memoryPushWorkLaunch = originalWork })
	var gotPushed, gotRemote []string
	memoryPushWorkLaunch = func(_ string, _ string, pushed, remote string) error {
		gotPushed = append(gotPushed, pushed)
		gotRemote = append(gotRemote, remote)
		return nil
	}

	list := "630041bf5b7670001df6eaedced9fb99247e6782,d2a89cd67f6d23b0a84830e5985944a4ee585d41"
	if _, err := execute(t, newMemoryNotifyCommand(opts), "--event", "push", "--pushed", list, "--remote", "https://example.com/repo.git"); err != nil {
		t.Fatal(err)
	}
	if len(gotPushed) != 1 || gotPushed[0] != list {
		t.Fatalf("push must forward the ref list verbatim, got %v", gotPushed)
	}
	if len(gotRemote) != 1 || gotRemote[0] != "https://example.com/repo.git" {
		t.Fatalf("push must forward the remote URL, got %v", gotRemote)
	}
}

// Tips are honored only for a push to the repo's primary remote: a push to a
// fork delivers commits the hosted mirror never sees, so its SHAs must not
// qualify anchors (trail 3106 finding).
func TestPushWorkCommandPassesTipsToSync(t *testing.T) {
	opts, _ := memoryAdminCommandFixture(t)
	opts.Runner.(*fakeCommandRunner).responses[fakeCommandKey("git", "remote", "get-url", "origin")] = fakeCommandResponse{stdout: "https://example.com/repo.git\n"}
	_, tips := captureNotifyHostedSyncTips(t)

	list := "630041bf5b7670001df6eaedced9fb99247e6782, d2a89cd67f6d23b0a84830e5985944a4ee585d41,"
	if _, err := execute(t, newMemoryPushWorkCommand(opts), "--pushed", list, "--remote", "https://example.com/repo.git"); err != nil {
		t.Fatal(err)
	}
	want := []string{"630041bf5b7670001df6eaedced9fb99247e6782", "d2a89cd67f6d23b0a84830e5985944a4ee585d41"}
	if len(*tips) != 1 || len((*tips)[0]) != 2 || (*tips)[0][0] != want[0] || (*tips)[0][1] != want[1] {
		t.Fatalf("push work must split the list into tips (empties dropped), got %v", *tips)
	}
}

// A repo with a separate push URL still gets the same-beat shortcut: the
// pre-push hook reports the PUSH URL, so the guard accepts either of origin's
// configured URLs.
func TestPushWorkCommandAcceptsOriginPushURL(t *testing.T) {
	opts, _ := memoryAdminCommandFixture(t)
	runner := opts.Runner.(*fakeCommandRunner)
	runner.responses[fakeCommandKey("git", "remote", "get-url", "origin")] = fakeCommandResponse{stdout: "https://example.com/repo.git\n"}
	runner.responses[fakeCommandKey("git", "remote", "get-url", "--push", "origin")] = fakeCommandResponse{stdout: "ssh://push.example.com/repo.git\n"}
	_, tips := captureNotifyHostedSyncTips(t)

	if _, err := execute(t, newMemoryPushWorkCommand(opts), "--pushed", "630041bf5b7670001df6eaedced9fb99247e6782", "--remote", "ssh://push.example.com/repo.git"); err != nil {
		t.Fatal(err)
	}
	if len(*tips) != 1 || len((*tips)[0]) != 1 {
		t.Fatalf("origin's push URL must qualify tips, got %v", *tips)
	}
}

func TestPushWorkCommandDropsTipsForForeignRemote(t *testing.T) {
	opts, _ := memoryAdminCommandFixture(t)
	opts.Runner.(*fakeCommandRunner).responses[fakeCommandKey("git", "remote", "get-url", "origin")] = fakeCommandResponse{stdout: "https://example.com/repo.git\n"}
	_, tips := captureNotifyHostedSyncTips(t)

	for name, remote := range map[string]string{
		"fork remote":    "https://example.com/fork.git",
		"missing remote": "",
	} {
		if _, err := execute(t, newMemoryPushWorkCommand(opts), "--pushed", "630041bf5b7670001df6eaedced9fb99247e6782", "--remote", remote); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for i, got := range *tips {
		if len(got) != 0 {
			t.Fatalf("call %d: tips for a non-primary remote must be dropped, got %v", i, got)
		}
	}
	if len(*tips) != 2 {
		t.Fatalf("expected two sync calls, got %d", len(*tips))
	}
}

func TestPushWorkCommandRunsSync(t *testing.T) {
	opts, _ := memoryAdminCommandFixture(t)
	calls := captureNotifyHostedSync(t)

	if _, err := execute(t, newMemoryPushWorkCommand(opts), "--branch", "feat-x"); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("push work must run one repo-wide sync, got %d", *calls)
	}
}
