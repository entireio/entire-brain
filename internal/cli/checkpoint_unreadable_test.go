package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
	"github.com/spf13/cobra"
)

const (
	unreadableLocalID  = "aaa111aaa111"
	unreadableRemoteID = "bbb222bbb222"
	readableRemoteID   = "ccc333ccc333"
)

// unreadableCheckpointFixture is a brain whose repository configures a
// checkpoint remote, so manual exports take routed discovery. The routed list
// names two checkpoints: one whose bytes are in the local store, and one that
// only Entire can answer for. answer decides what `checkpoint explain` says
// about the second.
func unreadableCheckpointFixture(t *testing.T, answer fakeCommandResponse) (Options, string, repoStorage, *fakeCommandRunner) {
	t.Helper()
	repoDir, runner := compactV1Fixture(t, true)
	settings := `{"enabled":true,"strategy_options":{"checkpoint_remote":{"provider":"github","repo":"entireio/cli-checkpoints"}}}`
	if err := os.WriteFile(filepath.Join(repoDir, ".entire", "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	runner.responses[fakeCommandKey("git", "cat-file", "-t", v1MainRef+":aa/a111aaa111/0/transcript.jsonl")] = fakeCommandResponse{stdout: "blob\n"}
	runner.responses[fakeCommandKey("git", "remote", "get-url", "origin")] = fakeCommandResponse{stdout: "https://github.com/entireio/cli.git\n"}
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + readableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	runner.responses[unreadableExplainKey()] = answer
	runner.responses[fakeCommandKey("entire", "checkpoint", "explain", "--json", readableRemoteID)] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + readableRemoteID + `","branch":"main","sessions":[{"session_id":"session-three","branch":"main"}]}`,
	}
	// The local-only store read routed discovery uses to skip asking Entire
	// about checkpoints whose bytes are already here.
	root := checkpointPath(unreadableLocalID)
	runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", v1MainRef, v1OriginRef)] = fakeCommandResponse{stdout: v1MainRef + "\n"}
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", v1MainRef)] = fakeCommandResponse{stdout: "" +
		"100644 blob 1111111111111111111111111111111111111111\t" + root + "/metadata.json\n" +
		"100644 blob 2222222222222222222222222222222222222222\t" + root + "/0/metadata.json\n" +
		"100644 blob 3333333333333333333333333333333333333333\t" + root + "/0/full.jsonl\n" +
		"100644 blob 4444444444444444444444444444444444444444\t" + root + "/0/transcript.jsonl\n"}
	for oid, path := range map[string]string{
		"1111111111111111111111111111111111111111": root + "/metadata.json",
		"2222222222222222222222222222222222222222": root + "/0/metadata.json",
		"3333333333333333333333333333333333333333": root + "/0/full.jsonl",
		"4444444444444444444444444444444444444444": root + "/0/transcript.jsonl",
	} {
		runner.responses[fakeCommandKey("git", "cat-file", "-p", oid)] = runner.responses[fakeCommandKey("git", "cat-file", "-p", v1MainRef+":"+path)]
	}

	// Not a partial clone: a transcript missing from the local store is
	// definitively missing, so its session is skipped rather than refused.
	runner.responses[fakeCommandKey("git", "config", "--get-regexp", `\.promisor$`)] = fakeCommandResponse{err: stubExitError{code: 1}}
	opts := Options{
		Version: "test",
		Runner:  runner,
		Env:     EntireEnv{RepoRoot: repoDir, PluginDataDir: t.TempDir(), PluginStateDir: t.TempDir(), PluginCacheDir: t.TempDir()},
		Now:     func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) },
	}
	storage, err := repoStoragePaths(context.Background(), runner, opts.Env, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	return opts, repoDir, storage, runner
}

func unreadableExplainKey() string {
	return fakeCommandKey("entire", "checkpoint", "explain", "--json", unreadableRemoteID)
}

// hostCLIFailure is how runExecCommand reports a failed child: the command,
// the exit status, then whatever the child wrote to stderr.
func hostCLIFailure(stderr string) fakeCommandResponse {
	return fakeCommandResponse{
		stderr: stderr,
		err:    errors.New("entire [checkpoint explain --json " + unreadableRemoteID + "]: exit status 1: " + stderr),
	}
}

var checkpointNotFound = hostCLIFailure("Error: checkpoint not found: " + unreadableRemoteID + "\n")

func countCalls(runner *fakeCommandRunner, key string) int {
	n := 0
	for _, call := range runner.calls {
		if fakeCommandKey(call.name, call.args...) == key {
			n++
		}
	}
	return n
}

type workerLaunch struct {
	delay    time.Duration
	failures int
}

// captureWorkerRelaunches records what the worker would schedule next instead
// of starting a process.
func captureWorkerRelaunches(t *testing.T) *[]workerLaunch {
	t.Helper()
	old := memoryWorkerLaunchAfter
	t.Cleanup(func() { memoryWorkerLaunchAfter = old })
	launches := &[]workerLaunch{}
	memoryWorkerLaunchAfter = func(_ string, delay time.Duration, failures int) error {
		*launches = append(*launches, workerLaunch{delay, failures})
		return nil
	}
	return launches
}

func prepassRelaunches(launches []workerLaunch) []workerLaunch {
	var out []workerLaunch
	for _, launch := range launches {
		if launch.failures > 0 {
			out = append(out, launch)
		}
	}
	return out
}

func manifestSessionIDs(t *testing.T, brainDir string) map[string]bool {
	t.Helper()
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	ids := map[string]bool{}
	for _, session := range manifest.Sessions {
		ids[session.SessionID] = true
	}
	return ids
}

func manualSessionRefresh(t *testing.T, opts Options) {
	t.Helper()
	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err != nil {
		t.Fatalf("manual refresh: %v\n%s", err, out)
	}
}

func runWorkerOnce(t *testing.T, opts Options) string {
	t.Helper()
	out, err := execute(t, newMemoryWorkerCommand(opts), "--once")
	if err != nil {
		t.Fatalf("worker: %v\n%s", err, out)
	}
	return out
}

func checkLocalCheckpointReads(t *testing.T, runner *fakeCommandRunner) {
	t.Helper()
	for _, call := range runner.calls {
		if len(call.args) == 0 {
			continue
		}
		if call.name == "entire" && call.args[0] == "checkpoint" {
			t.Errorf("background checkpoint command: %v", call.args)
		}
		if call.name == "git" {
			switch call.args[0] {
			case "fetch", "pull", "ls-remote":
				t.Errorf("background network command: %v", call.args)
			case "ls-tree", "cat-file", "log":
				if call.env[gitNoLazyFetchEnv] != "1" {
					t.Errorf("lazy fetch enabled: %v", call.args)
				}
			}
		}
	}
}

func TestBackgroundExportsOnlyReadLocalCheckpoints(t *testing.T) {
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	launches := captureWorkerRelaunches(t)
	runner.calls = nil
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatal(out)
	}
	if !manifestSessionIDs(t, storage.BrainDir)["session-one"] {
		t.Fatal("the worker did not publish the local session")
	}
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
	if _, err := watchShortTermDelta(t.Context(), &cobra.Command{}, opts, repoDir); err != nil {
		t.Fatal(err)
	}
	if !manifestSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("the watcher did not index the newly fetched session")
	}
	refresh := watchDeterministicRefreshOptions(false)
	refresh.unattended = true
	if mirror, err := runRefreshExportPhase(t.Context(), opts, refresh, false, nil); err != nil || mirror != nil {
		t.Fatalf("background consolidation: mirror=%v err=%v", mirror, err)
	}
	checkLocalCheckpointReads(t, runner)
	if len(prepassRelaunches(*launches)) != 0 || statusUnreadableCheckpoints(storage.BrainDir) != nil {
		t.Fatal("local indexing should not schedule a retry or report a remote failure")
	}
}

func TestManualRefreshRetriesAKnownUnreadableCheckpoint(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)
	runWorkerOnce(t, opts)
	if countCalls(runner, unreadableExplainKey()) != 1 || statusUnreadableCheckpoints(storage.BrainDir) == nil {
		t.Fatal("local indexing retried or forgot a remote read failure")
	}
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"bbb222bbb222","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	manualSessionRefresh(t, opts)
	if countCalls(runner, unreadableExplainKey()) != 2 || statusUnreadableCheckpoints(storage.BrainDir) != nil {
		t.Fatal("manual refresh did not retry and clear the remote read failure")
	}
}

func TestBackgroundExportKeepsMemoryUntilLocalRecovery(t *testing.T) {
	for _, inventory := range []string{"partial", "empty", "unreadable metadata"} {
		t.Run(inventory, func(t *testing.T) {
			opts, repo, storage, runner := publishBothThenLoseOne(t)
			dir := storage.BrainDir
			rec := storedSessionMemory(t, opts, dir)
			runner.responses[fakeCommandKey("git", "rev-parse", "--git-common-dir")] = fakeCommandResponse{stdout: "common\n"}
			writeBundleTestFile(t, filepath.Join(repo, "common", "entire-deleted-checkpoints.json"), `{"checkpoint_ids":["bbb222bbb222"]}`)
			switch inventory {
			case "empty":
				setLocalCheckpoints(runner, nil)
			case "unreadable metadata":
				// Use a new object ID so the existing metadata cache cannot serve it.
				tree := fakeCommandKey("git", "ls-tree", "-r", v1MainRef)
				listing := runner.responses[tree].stdout
				badOID := strings.Repeat("f", 40)
				runner.responses[tree] = fakeCommandResponse{stdout: strings.ReplaceAll(listing, strings.Repeat("2", 39)+"c", badOID)}
				runner.responses[fakeCommandKey("git", "cat-file", "-p", badOID)] = fakeCommandResponse{stdout: "bad metadata"}
			}
			runner.calls = nil
			refresh := watchDeterministicRefreshOptions(false)
			refresh.unattended = true
			for range 2 {
				if mirror, err := runRefreshExportPhase(t.Context(), opts, refresh, false, nil); err != nil || mirror != nil {
					t.Fatalf("background export: mirror=%v err=%v", mirror, err)
				}
				checkHeldSessionMemory(t, opts, repo, dir, rec)
			}
			if inventory == "partial" && !unavailableSessionIDs(t, dir)["session-two"] {
				t.Fatal("partial inventory discarded the missing session")
			}
			if inventory != "partial" && !manifestSessionIDs(t, dir)["session-two"] {
				t.Fatal("unavailable local store replaced the last good index")
			}
			setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
			if _, err := runRefreshExportPhase(t.Context(), opts, refresh, false, nil); err != nil {
				t.Fatal(err)
			}
			checkSessionMemory(t, dir, rec, true)
			checkLocalCheckpointReads(t, runner)
		})
	}
}

func TestBackgroundExportSkipsUnfetchedTranscriptInPartialClone(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	dir := storage.BrainDir
	rec := storedSessionMemory(t, opts, dir)
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
	runner.responses[fakeCommandKey("git", "config", "--get-regexp", `\.promisor$`)] = fakeCommandResponse{stdout: "remote.origin.promisor true\n"}
	spec := v1MainRef + ":" + checkpointPath(unreadableRemoteID) + "/0/transcript.jsonl"
	probe := fakeCommandKey("git", "cat-file", "-t", spec)
	runner.responses[probe] = fakeCommandResponse{err: stubExitError{code: 128}}
	runner.responses[fakeCommandKey("git", "cat-file", "-e", spec)] = fakeCommandResponse{err: stubExitError{code: 1}}
	runner.calls = nil
	if _, err := watchShortTermDelta(t.Context(), &cobra.Command{}, opts, repo); err != nil {
		t.Fatal(err)
	}
	if !manifestSessionIDs(t, dir)["session-one"] || !unavailableSessionIDs(t, dir)["session-two"] {
		t.Fatal("expected only the unfetched transcript to be unavailable")
	}
	checkHeldSessionMemory(t, opts, repo, dir, rec)
	runner.responses[probe] = fakeCommandResponse{stdout: "blob\n"}
	if _, err := watchShortTermDelta(t.Context(), &cobra.Command{}, opts, repo); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, dir, rec, true)
	checkLocalCheckpointReads(t, runner)
}

func TestBackgroundExportHoldsMissingReplacementUntilReadable(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	dir := storage.BrainDir
	rec := storedSessionMemory(t, opts, dir)
	// Only the replacement's metadata is local. The old checkpoint is gone.
	setLocalCheckpoints(runner, map[string]string{readableRemoteID: "session-two"})
	// The fake tree reuses object IDs when its first checkpoint changes.
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(checkpointMetadataCachePath))); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	runner.responses[fakeCommandKey("git", "config", "--get-regexp", `\.promisor$`)] = fakeCommandResponse{stdout: "remote.origin.promisor true\n"}
	spec := v1MainRef + ":" + checkpointPath(readableRemoteID) + "/0/transcript.jsonl"
	probe := fakeCommandKey("git", "cat-file", "-t", spec)
	runner.responses[probe] = fakeCommandResponse{err: stubExitError{code: 128}}
	runner.responses[fakeCommandKey("git", "cat-file", "-e", spec)] = fakeCommandResponse{err: stubExitError{code: 1}}
	runner.calls = nil
	background := watchDeterministicRefreshOptions(false)
	background.unattended = true
	for range 2 {
		if _, err := runRefreshExportPhase(t.Context(), opts, background, false, nil); err != nil {
			t.Fatal(err)
		}
		if !manifestSessionIDs(t, dir)["session-one"] {
			t.Fatal("a missing replacement erased the last good index")
		}
		checkHeldSessionMemory(t, opts, repo, dir, rec)
	}
	runner.responses[probe] = fakeCommandResponse{stdout: "blob\n"}
	if _, err := runRefreshExportPhase(t.Context(), opts, background, false, nil); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, dir, rec, true)
	checkLocalCheckpointReads(t, runner)
}

func TestEmptyLocalScanAfterPartialExportHoldsOmittedMemory(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	dir := storage.BrainDir
	rec := storedSessionMemory(t, opts, dir)
	branch := fakeRoutedCheckpointListKey("entire", false)
	runner.responses[branch] = fakeCommandResponse{stdout: `[{"checkpoint_id":"aaa111aaa111","is_logs_only":true,"session_ids":["session-one"]}]`}
	partial := func() {
		t.Helper()
		if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--scope", "branch"); err != nil {
			t.Fatalf("branch refresh: %v, %s", err, out)
		}
	}
	partial()
	if manifestSessionIDs(t, dir)["session-two"] {
		t.Fatal("branch refresh should omit session-two")
	}
	checkSessionMemory(t, dir, rec, true)
	setLocalCheckpoints(runner, nil)
	runner.calls = nil
	background := watchDeterministicRefreshOptions(false)
	background.unattended = true
	if _, err := runRefreshExportPhase(t.Context(), opts, background, false, nil); err != nil {
		t.Fatal(err)
	}
	if !manifestSessionIDs(t, dir)["session-one"] {
		t.Fatal("empty scan erased the branch index")
	}
	checkLocalCheckpointReads(t, runner)
	checkHeldSessionMemory(t, opts, repo, dir, rec)

	// There is no checkpoint error in the ledger. The partial refresh
	// must carry the hold for the omitted session on its own.
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one"})
	partial()
	if loadUnreadableCheckpoints(dir).NoLocalSessions || !unavailableSessionIDs(t, dir)["session-two"] {
		t.Fatal("partial recovery must replace the global hold with a session hold")
	}
	checkHeldSessionMemory(t, opts, repo, dir, rec)
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
	runner.responses[branch] = fakeCommandResponse{stdout: `[
		{"checkpoint_id":"aaa111aaa111","is_logs_only":true,"session_ids":["session-one"]},
		{"checkpoint_id":"bbb222bbb222","is_logs_only":true,"session_ids":["session-two"]}
	]`}
	partial()
	checkSessionMemory(t, dir, rec, true)
}

func TestFailedRefreshKeepsEmptyLocalScanHold(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	dir := storage.BrainDir
	rec := storedSessionMemory(t, opts, dir)
	setLocalCheckpoints(runner, nil)
	background := watchDeterministicRefreshOptions(false)
	background.unattended = true
	if _, err := runRefreshExportPhase(t.Context(), opts, background, false, nil); err != nil {
		t.Fatal(err)
	}
	// A failed read of an unrelated checkpoint must not reinstate the
	// old manifest as evidence for session-two.
	all := fakeRoutedCheckpointListKey("entire", true)
	runner.responses[all] = fakeCommandResponse{stdout: `[{"checkpoint_id":"ccc333ccc333","is_logs_only":true}]`}
	runner.responses[fakeCommandKey("entire", "checkpoint", "explain", "--json", readableRemoteID)] = checkpointNotFound
	if _, err := execute(t, NewRootCommand(opts), "refresh", "sessions"); !errors.Is(err, errCheckpointsUnreadable) {
		t.Fatalf("expected the unreadable checkpoint to prevent publication, got %v", err)
	}
	status := statusUnreadableCheckpoints(dir)
	if !strings.Contains(status.notice(), "search and uploads") || !strings.Contains(status.notice(), readableRemoteID) || !strings.Contains(status.remedy("entire brain"), "checkpoint explain") {
		t.Fatalf("expected both the local hold and the failed checkpoint in status: %+v", status)
	}
	checkHeldSessionMemory(t, opts, repo, dir, rec)
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
	runner.responses[all] = fakeCommandResponse{stdout: `[
		{"checkpoint_id":"aaa111aaa111","is_logs_only":true,"session_ids":["session-one"]},
		{"checkpoint_id":"bbb222bbb222","is_logs_only":true,"session_ids":["session-two"]}
	]`}
	manualSessionRefresh(t, opts)
	checkSessionMemory(t, dir, rec, true)
}

func TestLocalReadErrorNeverFallsBackToRemoteDiscovery(t *testing.T) {
	opts, repo, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", v1MainRef)] = fakeCommandResponse{err: errors.New("unreadable local tree")}
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", "--name-only", v1MainRef)] = fakeCommandResponse{err: errors.New("unreadable local tree")}
	runner.calls = nil
	if _, err := watchShortTermDelta(t.Context(), &cobra.Command{}, opts, repo); err == nil {
		t.Fatal("local read failure was reported as success")
	}
	checkLocalCheckpointReads(t, runner)
}

func TestManualNetworkFailureIsNotRecordedAsUnreadable(t *testing.T) {
	opts, _, storage, _ := unreadableCheckpointFixture(t, hostCLIFailure("ssh: Could not resolve hostname github.com\n"))
	if _, err := execute(t, NewRootCommand(opts), "refresh", "sessions"); err == nil {
		t.Fatal("a network failure must fail the refresh")
	}
	if ledger := loadUnreadableCheckpoints(storage.BrainDir); len(ledger.Checkpoints) != 0 {
		t.Fatalf("a network failure was recorded as unreadable: %+v", ledger)
	}
}

func TestAuthDenialStopsManualRefresh(t *testing.T) {
	const otherID = "ddd444ddd444"
	denied := hostCLIFailure("sign_and_send_pubkey: signing failed for ED25519 \"key\" from agent: agent refused operation\ngit@github.com: Permission denied (publickey).\n")
	opts, _, storage, runner := unreadableCheckpointFixture(t, denied)
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + otherID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	otherKey := fakeCommandKey("entire", "checkpoint", "explain", "--json", otherID)
	runner.responses[otherKey] = denied
	out, err := execute(t, NewRootCommand(opts), "refresh", "sessions")
	if asked := countCalls(runner, unreadableExplainKey()) + countCalls(runner, otherKey); asked != 1 {
		t.Fatalf("kept asking after an auth denial: %d reads, want 1", asked)
	}
	if err == nil || !strings.Contains(err.Error()+out, "refused credentials") {
		t.Fatalf("expected a credential error: %v %s", err, out)
	}
	if ledger := loadUnreadableCheckpoints(storage.BrainDir); len(ledger.Checkpoints) != 0 {
		t.Fatalf("an auth denial was recorded as unreadable: %+v", ledger)
	}
}

// A pass that stops early has not asked about every checkpoint, so it has
// learned nothing about the ones it never reached and must not forget them.
func TestAPassStoppedByACredentialDenialKeepsTheRecordedCheckpoints(t *testing.T) {
	const otherID = "ddd444ddd444"
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)

	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + otherID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	runner.responses[fakeCommandKey("entire", "checkpoint", "explain", "--json", otherID)] = hostCLIFailure("git@github.com: Permission denied (publickey).\n")
	if _, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err == nil {
		t.Fatal("a refresh stopped by a credential denial reported success")
	}
	if _, ok := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID]; !ok {
		t.Fatal("a pass that never reached the recorded checkpoint forgot it")
	}
}

// A checkpoint Entire no longer lists is nothing this brain skips, so status
// must stop counting it.
func TestACheckpointNoLongerListedLeavesTheRecord(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)

	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + readableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	manualSessionRefresh(t, opts)
	if notice := statusUnreadableCheckpoints(storage.BrainDir); notice != nil {
		t.Fatalf("status still counts a checkpoint Entire no longer lists: %+v", notice)
	}
}

// The retry of a recorded checkpoint can fail for a
// reason that clears by itself. That is no answer about the checkpoint, so
// once the network or the credential is back, the next pass must ask again.
func TestARetryThatFailsTransientlyIsAskedAgainOnTheNextPass(t *testing.T) {
	opts, _, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)

	runner.responses[unreadableExplainKey()] = hostCLIFailure("ssh: Could not resolve hostname github.com\n")
	if _, err := execute(t, NewRootCommand(opts), "refresh", "sessions"); err == nil {
		t.Fatal("expected transient error")
	}

	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	manualSessionRefresh(t, opts)
	if got := countCalls(runner, unreadableExplainKey()); got != 3 {
		t.Fatalf("a checkpoint whose retry failed transiently was skipped once the cause cleared: asked %d times, want 3", got)
	}
}

// setLocalCheckpoints replaces the local checkpoint store with these
// checkpoints, each holding one session, the way the compact v1 fixture lays
// out its one checkpoint.
func setLocalCheckpoints(runner *fakeCommandRunner, sessions map[string]string) {
	var names, objects strings.Builder
	n := 0
	for _, id := range []string{unreadableLocalID, unreadableRemoteID, readableRemoteID} {
		sessionID, ok := sessions[id]
		if !ok {
			continue
		}
		root := checkpointPath(id)
		files := map[string]string{
			root + "/metadata.json":      `{"branch":"main","sessions":[{"metadata":"/` + root + `/0/metadata.json","transcript":"/` + root + `/0/full.jsonl","compact_transcript":"/` + root + `/0/transcript.jsonl"}]}`,
			root + "/0/metadata.json":    `{"checkpoint_id":"` + id + `","session_id":"` + sessionID + `","branch":"main","created_at":"2026-01-01T00:00:00Z"}`,
			root + "/0/full.jsonl":       "{\"raw\":true}\n",
			root + "/0/transcript.jsonl": "{\"compact\":true}\n",
		}
		for _, path := range []string{root + "/metadata.json", root + "/0/metadata.json", root + "/0/full.jsonl", root + "/0/transcript.jsonl"} {
			n++
			oid := strings.Repeat(string(rune('0'+n%10)), 39) + string(rune('a'+n))
			names.WriteString(path + "\n")
			objects.WriteString("100644 blob " + oid + "\t" + path + "\n")
			runner.responses[fakeCommandKey("git", "cat-file", "-p", oid)] = fakeCommandResponse{stdout: files[path]}
			runner.responses[fakeCommandKey("git", "cat-file", "-p", v1MainRef+":"+path)] = fakeCommandResponse{stdout: files[path]}
		}
		runner.responses[fakeCommandKey("git", "cat-file", "-t", v1MainRef+":"+root+"/0/transcript.jsonl")] = fakeCommandResponse{stdout: "blob\n"}
	}
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", "--name-only", v1MainRef)] = fakeCommandResponse{stdout: names.String()}
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", v1MainRef)] = fakeCommandResponse{stdout: objects.String()}
}

// The refusal this change bypasses existed so a partial catalog could not
// drop published history. A session the brain already published from a
// checkpoint that later turns unreadable gets the treatment a vanished
// checkpoint already gets: it leaves the served sessions, because the brain
// cannot serve bytes it does not have, but it stays a catalog member so its
// derived facts are not treated as deleted, on every export while the
// checkpoint stays unreadable, and it comes back once the checkpoint reads
// again. A partial clone must reach the same state: its missing bytes could
// still be fetched, but the session never needs them to stay a member.
func TestAPublishedSessionFromANowUnreadableCheckpointKeepsItsFactsAndReturns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial bool
	}{{"full clone", false}, {"partial clone", true}} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
			captureWorkerRelaunches(t)
			listBoth := func(remoteSessions string) {
				runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true` + remoteSessions + `},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
			}
			refresh := func() {
				t.Helper()
				if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err != nil {
					t.Fatalf("refresh: %v\n%s", err, out)
				}
			}
			unattended := func(label string) {
				t.Helper()
				if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
					t.Fatalf("%s: the worker failed its prepass: %s", label, out)
				}
				manifest, err := bmanifest.Load(storage.BrainDir)
				if err != nil {
					t.Fatal(err)
				}
				served := map[string]bool{}
				for _, session := range manifest.Sessions {
					served[session.SessionID] = true
				}
				member := false
				for _, session := range manifest.UnavailableSessions {
					member = member || session.SessionID == "session-two"
				}
				if !served["session-one"] {
					t.Fatalf("%s: the readable checkpoint's session was not published: %v", label, served)
				}
				if served["session-two"] {
					t.Fatalf("%s: the brain still serves a session whose checkpoint bytes are gone", label)
				}
				if !member {
					t.Fatalf("%s: the published session was dropped outright, so its facts would read as deleted: %+v", label, manifest.UnavailableSessions)
				}
			}

			// Publish both checkpoints while both are local.
			setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
			listBoth(`,"session_ids":["session-two"]`)
			refresh()
			if ids := manifestSessionIDs(t, storage.BrainDir); !ids["session-one"] || !ids["session-two"] {
				t.Fatalf("setup did not publish both sessions: %v", ids)
			}
			if tc.partial {
				runner.responses[fakeCommandKey("git", "config", "--get-regexp", `\.promisor$`)] = fakeCommandResponse{stdout: "remote.origin.promisor true\n"}
			}

			rec := hostedSyncAnchoredFact("recover this decision", opts.Now(), factAnchor{
				SessionID: "session-two", CheckpointID: unreadableRemoteID, Transcript: "sessions/main/two.jsonl",
			})
			rec.Origin = factstore.OriginDistilled
			if err := factstore.Write(storage.BrainDir, []factRecord{rec}); err != nil {
				t.Fatal(err)
			}
			assertVisible := func(want bool) {
				t.Helper()
				rows, err := factstore.LoadForAgent(storage.BrainDir, "")
				if err != nil || len(rows) > 1 || (len(rows) == 1) != want || (want && rows[0].ID != rec.ID) {
					t.Fatalf("visible = %v, want %v: %v", rows, want, err)
				}
				if raw, err := factstore.Load(storage.BrainDir); err != nil || len(raw) != 1 || raw[0].ID != rec.ID {
					t.Fatalf("lost original record: %v, %v", raw, err)
				}
			}
			assertVisible(true)
			// The second checkpoint's files go missing and Entire cannot find it.
			setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one"})
			listBoth("")

			unattended("first export after the checkpoint turned unreadable")
			assertVisible(false)
			unattended("next export, refs unchanged")

			// The checkpoint reads again, but another one fails for a reason
			// that clears, so this export refuses and publishes nothing.
			runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + readableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
			readableKey := fakeCommandKey("entire", "checkpoint", "explain", "--json", readableRemoteID)
			readable := runner.responses[readableKey]
			runner.responses[readableKey] = hostCLIFailure("ssh: Could not resolve hostname github.com\n")
			runner.responses[unreadableExplainKey()] = fakeCommandResponse{
				stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
			}

			if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions"); err == nil {
				t.Fatalf("a transient failure must refuse the export: %s", out)
			}

			// Then it turns unreadable again. Its session must still be a
			// member: the refused export replaced nothing.
			runner.responses[readableKey] = readable
			runner.responses[unreadableExplainKey()] = checkpointNotFound
			listBoth("")

			unattended("export after a refused pass, unreadable again")
			assertVisible(false)

			// The files come back.
			setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
			listBoth(`,"session_ids":["session-two"]`)

			runWorkerOnce(t, opts)
			if !manifestSessionIDs(t, storage.BrainDir)["session-two"] {
				t.Fatal("the session did not return once its checkpoint read again")
			}
			assertVisible(true)
		})
	}
}

// The record describes checkpoints routed discovery skipped. Once the brain
// stops using routed discovery, no export updates it, so it must not outlive
// the switch as a status notice nothing can clear.
func TestLeavingRoutedDiscoveryClearsTheUnreadableNotice(t *testing.T) {
	opts, repoDir, storage, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)
	if statusUnreadableCheckpoints(storage.BrainDir) == nil {
		t.Fatal("setup did not record the unreadable checkpoint")
	}

	if err := os.WriteFile(filepath.Join(repoDir, ".entire", "settings.json"), []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err != nil {
		t.Fatalf("refresh: %v\n%s", err, out)
	}
	if notice := statusUnreadableCheckpoints(storage.BrainDir); notice != nil {
		t.Fatalf("a direct export left the routed notice behind: %+v", notice)
	}
}

func TestEmptyLocalStoreDoesNotStartRemoteRetries(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	setLocalCheckpoints(runner, nil)
	launches := captureWorkerRelaunches(t)
	runner.calls = nil
	runWorkerOnce(t, opts)
	checkLocalCheckpointReads(t, runner)
	if len(prepassRelaunches(*launches)) != 0 || statusUnreadableCheckpoints(storage.BrainDir) != nil {
		t.Fatal("empty local store started a retry or recorded a remote failure")
	}
}

func TestClassifyCheckpointReadFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want checkpointReadFailureClass
	}{
		{"not found", checkpointNotFound.err, checkpointReadUnreadable},
		{"corrupt checkpoint metadata", errors.New("exit status 1: failed to parse metadata.json: unexpected end of JSON input"), checkpointReadUnreadable},
		{"corrupt session metadata", errors.New("exit status 1: failed to parse session metadata: invalid character"), checkpointReadUnreadable},
		{"publickey", errors.New("exit status 1: git@github.com: Permission denied (publickey)."), checkpointReadAuthDenied},
		{"agent refused", errors.New("exit status 1: sign_and_send_pubkey: signing failed: agent refused operation"), checkpointReadAuthDenied},
		{"https credentials", errors.New("exit status 128: fatal: could not read Username for 'https://github.com': terminal prompts disabled"), checkpointReadAuthDenied},
		{"https auth failed", errors.New("exit status 128: remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/x/y.git/'"), checkpointReadAuthDenied},
		// Not a credential: unlocking an agent does not fix a changed host key.
		{"host key", errors.New("exit status 128: Host key verification failed.\nfatal: Could not read from remote repository."), checkpointReadTransient},
		{"dns", errors.New("exit status 128: ssh: Could not resolve hostname github.com"), checkpointReadTransient},
		{"timeout", context.DeadlineExceeded, checkpointReadTransient},
		{"unparseable explain output", errors.New("parse checkpoint json: unexpected EOF"), checkpointReadTransient},
		{"unknown", errors.New("temporary metadata unavailable"), checkpointReadTransient},
		{"breaker", errCheckpointDetailBreakerOpen, checkpointReadTransient},
	} {
		if got := classifyCheckpointReadFailure(tc.err); got != tc.want {
			t.Errorf("%s: classified %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The notice lives where status already reports problems, once, with what to
// do — not as a log line repeated every tick.
func TestStatusExplainsEmptyLocalScanUntilRecovery(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	setLocalCheckpoints(runner, nil)
	background := watchDeterministicRefreshOptions(false)
	background.unattended = true
	if _, err := runRefreshExportPhase(t.Context(), opts, background, false, nil); err != nil {
		t.Fatal(err)
	}
	report, err := buildAvailableBrainStatusReport(t.Context(), opts, repo)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(report.UnreadableCheckpoints)
	if err != nil || !strings.Contains(string(data), `"no_local_sessions":true`) || !strings.Contains(string(data), `"count":0`) {
		t.Fatalf("expected a local hold without checkpoint failures, got %s, %v", data, err)
	}
	if (statusHealth{Unreadable: report.UnreadableCheckpoints}).Healthy() {
		t.Fatal("a local hold alone must affect the health verdict")
	}
	text := renderStatusShortPlain(t, report)
	for _, want := range []string{"no readable local transcripts", "search and uploads", "fetch the missing checkpoints", " refresh`"} {
		if !strings.Contains(text, want) {
			t.Errorf("status text missing %q:\n%s", want, text)
		}
	}
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
	if _, err := runRefreshExportPhase(t.Context(), opts, background, false, nil); err != nil {
		t.Fatal(err)
	}
	if notice := statusUnreadableCheckpoints(storage.BrainDir); notice != nil {
		t.Fatalf("unexpected warning after recovery: %+v", notice)
	}
}

func TestStatusNamesUnreadableCheckpointsAndTheRemedy(t *testing.T) {
	opts, repoDir, _, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)

	report, err := buildAvailableBrainStatusReport(context.Background(), opts, repoDir)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"unreadable_checkpoints"`) || !strings.Contains(string(data), unreadableRemoteID) {
		t.Fatalf("status --json does not report the unreadable checkpoint: %s", data)
	}
	text := renderStatusShortPlain(t, report)
	for _, want := range []string{"unreadable", unreadableRemoteID, "checkpoint not found", "checkpoint explain", "refresh"} {
		if !strings.Contains(text, want) {
			t.Errorf("status text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "healthy") && !strings.Contains(text, "!") {
		t.Errorf("status called a brain with skipped checkpoints healthy:\n%s", text)
	}
}

// hostCLICodedFailure is a failed `checkpoint explain --json` from a CLI that
// reports why: the same exit and stderr as before, plus one error document on
// stdout. Older CLIs print nothing on stdout when the read fails.
func hostCLICodedFailure(code, stderr string) fakeCommandResponse {
	envelope, err := json.Marshal(map[string]any{"error": map[string]string{
		"code": code, "message": strings.TrimSpace(stderr), "target": unreadableRemoteID,
	}})
	if err != nil {
		panic(err)
	}
	response := hostCLIFailure(stderr)
	response.stdout = string(envelope) + "\n"
	return response
}

const (
	codedFetchFailedStderr = "Error: checkpoint " + unreadableRemoteID + " is not available locally and could not be fetched from the remote: failed to fetch entire/checkpoints/v1 from origin: git fetch: exit status 128 (ssh: connect to host github.com port 22: Connection refused\nfatal: Could not read from remote repository.)\n"
	codedAuthDeniedStderr  = "Error: checkpoint " + unreadableRemoteID + " is not available locally and could not be fetched from the remote: failed to fetch entire/checkpoints/v1 from origin: git fetch: exit status 128 (git@github.com: Permission denied (publickey).\nfatal: Could not read from remote repository.)\n"
)

// Manual refresh records coded errors. The next worker pass stays local.
func TestACodedFetchFailureIsRecordedAndTheRestPublished(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, hostCLICodedFailure("fetch_failed", codedFetchFailedStderr))
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)
	if !manifestSessionIDs(t, storage.BrainDir)["session-one"] {
		t.Fatal("the readable checkpoint's session was not published")
	}
	if got := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID].Reason; got != "fetch_failed" {
		t.Fatalf("recorded reason %q, want fetch_failed", got)
	}
	runWorkerOnce(t, opts)
	if got := countCalls(runner, unreadableExplainKey()); got != 1 {
		t.Fatalf("asked again with the refs unchanged: %d reads, want 1", got)
	}
}

// A coded auth denial stops the pass at the first read, as any denial does,
// and is recorded with the checkpoints the pass then left unasked, so the
// next pass raises no prompt either. The readable rest is published.
func TestACodedAuthDenialStopsThePassAndIsRecorded(t *testing.T) {
	const otherID = "ddd444ddd444"
	denied := hostCLICodedFailure("auth_denied", codedAuthDeniedStderr)
	opts, _, storage, runner := unreadableCheckpointFixture(t, denied)
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + otherID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	otherKey := fakeCommandKey("entire", "checkpoint", "explain", "--json", otherID)
	runner.responses[otherKey] = denied
	captureWorkerRelaunches(t)
	manualSessionRefresh(t, opts)
	if asked := countCalls(runner, unreadableExplainKey()) + countCalls(runner, otherKey); asked != 1 {
		t.Fatalf("kept asking after an auth denial: %d reads, want 1", asked)
	}
	if !manifestSessionIDs(t, storage.BrainDir)["session-one"] {
		t.Fatal("the readable checkpoint's session was not published")
	}
	ledger := loadUnreadableCheckpoints(storage.BrainDir)
	for _, id := range []string{otherID, unreadableRemoteID} {
		if got := ledger.Checkpoints[id].Reason; got != "auth_denied" {
			t.Fatalf("checkpoint %s recorded with reason %q, want auth_denied: %+v", id, got, ledger)
		}
	}
	runWorkerOnce(t, opts)
	if asked := countCalls(runner, unreadableExplainKey()) + countCalls(runner, otherKey); asked != 1 {
		t.Fatalf("the next pass asked again with the refs unchanged: %d reads, want 1", asked)
	}
}

// The code decides when there is one; older CLIs, and codes that say nothing
// specific, fall back to the stderr markers exactly as before.
func TestCheckpointDetailClassifiesByTheHostErrorCode(t *testing.T) {
	t.Parallel()
	partial := hostCLIFailure("ssh: Could not resolve hostname github.com\n")
	partial.stdout = `{"checkpoint_id":"` + unreadableRemoteID + `","sessions":[]}`
	garbage := hostCLIFailure("ssh: Could not resolve hostname github.com\n")
	garbage.stdout = "not json"
	for _, tc := range []struct {
		name       string
		response   fakeCommandResponse
		wantClass  checkpointReadFailureClass
		wantReason string
	}{
		{"old cli not found", checkpointNotFound, checkpointReadUnreadable, "checkpoint not found"},
		{"old cli key denied", hostCLIFailure("git@github.com: Permission denied (publickey).\n"), checkpointReadAuthDenied, ""},
		{"old cli network", hostCLIFailure("ssh: Could not resolve hostname github.com\n"), checkpointReadTransient, ""},
		{"coded not found", hostCLICodedFailure("checkpoint_not_found", "Error: checkpoint not found: "+unreadableRemoteID+"\n"), checkpointReadUnreadable, "checkpoint_not_found"},
		{"coded metadata invalid", hostCLICodedFailure("metadata_invalid", "Error: failed to parse metadata.json: unexpected end of JSON input\n"), checkpointReadUnreadable, "metadata_invalid"},
		{"coded fetch failed", hostCLICodedFailure("fetch_failed", codedFetchFailedStderr), checkpointReadUnreadable, "fetch_failed"},
		{"coded auth denied", hostCLICodedFailure("auth_denied", codedAuthDeniedStderr), checkpointReadUnreadable, "auth_denied"},
		{"generic code, known marker", hostCLICodedFailure("error", "Error: failed to parse metadata.json: invalid checkpoint_id\n"), checkpointReadUnreadable, "failed to parse metadata.json"},
		{"generic code, unknown cause", hostCLICodedFailure("error", "Error: ambiguous checkpoint prefix bbb\n"), checkpointReadTransient, ""},
		{"partial success envelope", partial, checkpointReadTransient, ""},
		{"unparseable stdout", garbage, checkpointReadTransient, ""},
	} {
		runner := &fakeCommandRunner{responses: map[string]fakeCommandResponse{unreadableExplainKey(): tc.response}}
		_, err := checkpointDetail(context.Background(), runner, t.TempDir(), "entire", unreadableRemoteID)
		if err == nil {
			t.Fatalf("%s: the failed read returned no error", tc.name)
		}
		if got := classifyCheckpointReadFailure(err); got != tc.wantClass {
			t.Errorf("%s: classified %q, want %q", tc.name, got, tc.wantClass)
		}
		if tc.wantClass == checkpointReadUnreadable {
			if got := unreadableReason(err); got != tc.wantReason {
				t.Errorf("%s: reason %q, want %q", tc.name, got, tc.wantReason)
			}
		}
	}
}

// Only the older CLI's "not found" can hide a failed fetch, so only it gets
// that caveat; a coded fetch failure says what to fix.
func TestStatusRemedyFollowsTheRecordedReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  fakeCommandResponse
		want    []string
		notWant []string
	}{
		{"old cli not found", checkpointNotFound, []string{"checkpoint not found", "can also mean the fetch failed"}, nil},
		{"coded not found", hostCLICodedFailure("checkpoint_not_found", "Error: checkpoint not found: "+unreadableRemoteID+"\n"), []string{"checkpoint_not_found"}, []string{"can also mean the fetch failed", "could not be read"}},
		{"coded fetch failed", hostCLICodedFailure("fetch_failed", codedFetchFailedStderr), []string{"fetch_failed", "checkpoint remote could not be read"}, []string{"can also mean the fetch failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, repoDir, _, _ := unreadableCheckpointFixture(t, tc.answer)
			captureWorkerRelaunches(t)
			manualSessionRefresh(t, opts)
			report, err := buildAvailableBrainStatusReport(context.Background(), opts, repoDir)
			if err != nil {
				t.Fatalf("status: %v", err)
			}
			text := renderStatusShortPlain(t, report)
			for _, want := range append(tc.want, "checkpoint explain", "refresh") {
				if !strings.Contains(text, want) {
					t.Errorf("status text missing %q:\n%s", want, text)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(text, notWant) {
					t.Errorf("status text has %q:\n%s", notWant, text)
				}
			}
		})
	}
}

// publishBothThenLoseOne publishes session-one and session-two through a real
// export, then makes session-two's checkpoint unreadable.
func publishBothThenLoseOne(t *testing.T) (Options, string, repoStorage, *fakeCommandRunner) {
	t.Helper()
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	list := func(remoteSessions string) {
		runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true` + remoteSessions + `},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	}
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
	list(`,"session_ids":["session-two"]`)
	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err != nil {
		t.Fatalf("refresh: %v\n%s", err, out)
	}
	if ids := manifestSessionIDs(t, storage.BrainDir); !ids["session-one"] || !ids["session-two"] {
		t.Fatalf("setup did not publish both sessions: %v", ids)
	}
	setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one"})
	list("")

	return opts, repoDir, storage, runner
}

func unavailableSessionIDs(t *testing.T, brainDir string) map[string]bool {
	t.Helper()
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, session := range manifest.UnavailableSessions {
		ids[session.SessionID] = true
	}
	return ids
}

// The record is the only place a skipped checkpoint's published sessions are
// kept by checkpoint. Publishing them as unavailable without it would leave
// the next export unable to find them again, and their facts would read as
// deleted. So an export that cannot write the record publishes nothing.
func TestAnExportThatCannotRecordUnreadableCheckpointsPublishesNothing(t *testing.T) {
	opts, _, storage, _ := publishBothThenLoseOne(t)
	blocked := unreadableCheckpointsFile(storage.BrainDir)
	if err := os.MkdirAll(filepath.Join(blocked, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}

	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions"); err == nil {
		t.Fatalf("an export that could not write the record still published: %s", out)
	}
	if !manifestSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("the manifest changed although the record of its unreadable checkpoint was never written")
	}
}

// Another export can record a checkpoint, and publish its sessions as
// unavailable, between this export's read of the record and its save. Saving
// from the earlier read would drop those sessions, which the manifest no
// longer serves, so nothing could bring them back.
func TestSavingTheRecordKeepsWhatAnotherExportRecordedMeanwhile(t *testing.T) {
	const otherID = "ddd444ddd444"
	opts, _, storage, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	ctx := context.Background()
	state := loadUnreadableCheckpointState(storage.BrainDir, true)

	// The other export, finishing first.
	now := opts.Now().UTC()
	concurrent := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{
		unreadableRemoteID: {Reason: "checkpoint not found", FirstSeen: now, LastSeen: now, Sessions: []bmanifest.UnavailableSession{{SessionID: "session-two", Branch: "main"}}},
		otherID:            {Reason: "checkpoint not found", FirstSeen: now, LastSeen: now, Sessions: []bmanifest.UnavailableSession{{SessionID: "session-four", Branch: "main"}}},
	}}
	if err := saveUnreadableCheckpoints(ctx, storage.BrainDir, concurrent); err != nil {
		t.Fatal(err)
	}

	asked := []checkpointListEntry{{CheckpointID: unreadableRemoteID, IsLogsOnly: true}, {CheckpointID: otherID, IsLogsOnly: true}}
	failures := []checkpointReadFailure{{CheckpointID: unreadableRemoteID, Class: checkpointReadUnreadable, Err: checkpointNotFound.err, Reason: "checkpoint not found"}}
	if err := state.save(ctx, asked, failures, now); err != nil {
		t.Fatal(err)
	}
	ledger := loadUnreadableCheckpoints(storage.BrainDir)
	if sessions := ledger.Checkpoints[unreadableRemoteID].Sessions; len(sessions) != 1 || sessions[0].SessionID != "session-two" {
		t.Fatalf("the save dropped the sessions another export recorded for the same checkpoint: %+v", ledger)
	}
	if sessions := ledger.Checkpoints[otherID].Sessions; len(sessions) != 1 || sessions[0].SessionID != "session-four" {
		t.Fatalf("the save dropped a checkpoint another export recorded: %+v", ledger)
	}
}

// A branch-scoped or checkpoint-limited export lists part of the catalog. A
// recorded checkpoint it does not list has not gone anywhere, so its record,
// and the published sessions it holds, must survive for the next full export.
func TestAPartialExportKeepsRecordsItDidNotList(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		key  string
	}{
		{"branch scope", []string{"--scope", "branch"}, fakeRoutedCheckpointListKey("entire", false)},
		{"checkpoint limit", []string{"--checkpoint-limit", "1"}, fakeCommandKey("entire", "checkpoint", "explain", "--json", "--search-all", "--limit", "1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, storage, runner := publishBothThenLoseOne(t)
			rec := storedSessionMemory(t, opts, storage.BrainDir)
			manualSessionRefresh(t, opts)
			if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
				t.Fatal("setup: session-two was not carried as unavailable")
			}

			runner.responses[tc.key] = fakeCommandResponse{stdout: `[{"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}]`}
			args := append([]string{"refresh", "sessions", "--entire-binary", "entire"}, tc.args...)
			if out, err := execute(t, NewRootCommand(opts), args...); err != nil {
				t.Fatalf("partial refresh: %v\n%s", err, out)
			}
			if _, ok := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID]; !ok {
				t.Fatal("a partial export dropped the record of a checkpoint it never listed")
			}

			checkSessionMemory(t, storage.BrainDir, rec, false)
			runWorkerOnce(t, opts)
			if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
				t.Fatal("after a partial export, the next full export lost the unreadable checkpoint's session")
			}
		})
	}
}

// A recorded checkpoint whose metadata reads again can still lack its
// transcripts, so its sessions are published only as unavailable. Its record
// must outlive that publish: if the checkpoint turns unreadable again, the
// manifest no longer serves those sessions, and the record is the only place
// that still ties them to it.
func TestARecoveredCheckpointWithoutTranscriptsKeepsItsRecord(t *testing.T) {
	opts, _, storage, runner := publishBothThenLoseOne(t)
	manualSessionRefresh(t, opts)

	// Entire reads the metadata again; the transcript is still not local.
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}

	manualSessionRefresh(t, opts)
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("metadata reads again: session-two is not carried as unavailable")
	}

	// Then it turns unreadable again.
	runner.responses[unreadableExplainKey()] = checkpointNotFound

	manualSessionRefresh(t, opts)
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("a session that was only ever unavailable since recovery was lost when its checkpoint turned unreadable again")
	}
}

// A session can become unavailable for want of its transcript while its
// checkpoint still reads, before any read of that checkpoint has failed. If
// the checkpoint later turns unreadable, the manifest no longer serves the
// session, so only a record made when it went unavailable still ties it to
// that checkpoint.
func TestASessionUnavailableBeforeItsCheckpointTurnsUnreadableKeepsItsFacts(t *testing.T) {
	opts, _, storage, runner := publishBothThenLoseOne(t)
	// The checkpoint still reads; only its transcript is gone.
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	manualSessionRefresh(t, opts)
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("setup: session-two was not published as unavailable")
	}

	runner.responses[unreadableExplainKey()] = checkpointNotFound

	manualSessionRefresh(t, opts)
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("a session that was unavailable before its checkpoint turned unreadable was dropped, so its facts would read as deleted")
	}
}

// An unreadable checkpoint protects its own memories without delaying
// removal of a different checkpoint the user explicitly deleted.
func TestMirrorSeparatesSkippedAndDeletedCheckpoints(t *testing.T) {
	brainDir := writePrivacyFixture(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	var facts []factRecord
	for _, id := range []string{unreadableRemoteID, "ddd444ddd444", "ccc333ccc333", ""} {
		facts = append(facts, factRecord{
			ID: "fact:from-" + id, Kind: factKindDecision, Text: "memory from " + id,
			Branch: "main", Origin: "distilled", Status: factStatusActive, CreatedAt: now, UpdatedAt: now,
			Provenance: []factAnchor{{CheckpointID: id, SessionID: "missing-" + id, Transcript: "sessions/other/older.jsonl"}},
		})
	}
	if err := factstore.Write(brainDir, facts); err != nil {
		t.Fatal(err)
	}
	ledger := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{
		unreadableRemoteID: {Reason: "checkpoint not found", FirstSeen: now, LastSeen: now},
	}}
	if err := saveUnreadableCheckpoints(t.Context(), brainDir, ledger); err != nil {
		t.Fatal(err)
	}
	counts, err := mirrorBrainToCheckpointCatalog(t.Context(), brainDir, map[string]bool{unreadableRemoteID: true, "ddd444ddd444": true}, now)
	if err != nil || counts.FactsDeleted != 1 {
		t.Fatalf("mirror: %+v, %v", counts, err)
	}
	remaining, err := factstore.Load(brainDir)
	if err != nil || len(remaining) != 3 {
		t.Fatalf("unexpected remaining records: %+v, %v", remaining, err)
	}
	for _, f := range remaining {
		if f.ID == "fact:from-ddd444ddd444" {
			t.Fatal("confirmed deletion was blocked by an unrelated checkpoint")
		}
	}
}

// The record of a session published as unavailable for a missing transcript
// must be on disk before the manifest stops serving the session: if the
// record cannot be written, the manifest must not change.
func TestTranscriptUnavailableSessionsAreRecordedBeforeTheManifestChanges(t *testing.T) {
	opts, _, storage, runner := publishBothThenLoseOne(t)
	// The checkpoint still reads; only its transcript is gone, so the early
	// save has nothing to write and only the publish step records it.
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	if err := os.MkdirAll(filepath.Join(unreadableCheckpointsFile(storage.BrainDir), "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions"); err == nil {
		t.Fatalf("an export that could not record a transcript-unavailable session still succeeded: %s", out)
	}
	if !manifestSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("the manifest stopped serving a session whose record was never written")
	}
}

// When Entire cannot list the catalog, discovery falls back to the local
// refs. That list is not the whole catalog, so it cannot show that a recorded
// checkpoint is gone.
func TestALocalOnlyFallbackListKeepsTheRecord(t *testing.T) {
	opts, _, storage, runner := publishBothThenLoseOne(t)
	manualSessionRefresh(t, opts)
	if _, ok := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID]; !ok {
		t.Fatal("setup: the unreadable checkpoint was not recorded")
	}

	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{
		stderr: "Error: could not list checkpoints\n",
		err:    errors.New("entire [checkpoint explain --json --search-all]: exit status 1: Error: could not list checkpoints"),
	}
	_, _ = execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire")
	if _, ok := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID]; !ok {
		t.Fatal("a local-only fallback list dropped the record of a checkpoint it could not see")
	}
}

// A complete inventory is evidence only about the checkpoints it saw. A
// checkpoint another export recorded after this one listed the catalog is not
// missing from it; dropping its record would drop the sessions it holds.
func TestAnOlderCompleteListKeepsACheckpointAnotherExportRecordedSince(t *testing.T) {
	const otherID = "ddd444ddd444"
	opts, _, storage, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	ctx := context.Background()
	state := loadUnreadableCheckpointState(storage.BrainDir, true)

	now := opts.Now().UTC()
	concurrent := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{
		otherID: {Reason: "checkpoint not found", FirstSeen: now, LastSeen: now, Sessions: []bmanifest.UnavailableSession{{SessionID: "session-four", Branch: "main"}}},
	}}
	if err := saveUnreadableCheckpoints(ctx, storage.BrainDir, concurrent); err != nil {
		t.Fatal(err)
	}

	asked := []checkpointListEntry{{CheckpointID: unreadableRemoteID, IsLogsOnly: true}}
	failures := []checkpointReadFailure{{CheckpointID: unreadableRemoteID, Class: checkpointReadUnreadable, Err: checkpointNotFound.err, Reason: "checkpoint not found"}}
	if err := state.save(ctx, asked, failures, now); err != nil {
		t.Fatal(err)
	}
	if sessions := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[otherID].Sessions; len(sessions) != 1 || sessions[0].SessionID != "session-four" {
		t.Fatalf("a list made before another export recorded a checkpoint dropped that record: %+v", loadUnreadableCheckpoints(storage.BrainDir))
	}
}

// A recorded checkpoint can read again with metadata that no longer names a
// session the brain published from it. The record keeps that session, and so
// must the manifest, or its facts read as deleted.
func TestARecoveredCheckpointThatNoLongerNamesASessionKeepsItUnavailable(t *testing.T) {
	opts, _, storage, runner := publishBothThenLoseOne(t)
	manualSessionRefresh(t, opts)

	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[]}`,
	}

	manualSessionRefresh(t, opts)
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("a session its recovered checkpoint no longer names left the manifest while its record still holds it")
	}
}

// holdExportPass holds the brain's export lock as another export would, until
// the test ends.
func holdExportPass(t *testing.T, brainDir string) {
	t.Helper()
	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- brainstore.WithExportPassLock(t.Context(), brainDir, 0, nil, func() error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	t.Cleanup(func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("holding export: %v", err)
		}
	})
}

// Two exports over one brain read and write the record and the manifest in
// separate steps, so the older view of one can overwrite what the other just
// wrote. An unattended pass that finds another export running asks nothing
// and writes nothing.
func TestAnUnattendedPassSkipsWhileAnotherExportRuns(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	holdExportPass(t, storage.BrainDir)

	runWorkerOnce(t, opts)
	if n := countCalls(runner, fakeCommandKey("git", "ls-tree", "-r", v1MainRef)); n != 0 {
		t.Fatalf("the pass read the checkpoint tree %d times while another export held the brain", n)
	}
	if _, err := os.Stat(unreadableCheckpointsFile(storage.BrainDir)); !os.IsNotExist(err) {
		t.Fatalf("the pass wrote the record while another export held the brain: %v", err)
	}
	if _, err := os.Stat(filepath.Join(storage.BrainDir, bmanifest.FileName)); !os.IsNotExist(err) {
		t.Fatalf("the pass published a manifest while another export held the brain: %v", err)
	}
}

// A refresh the user runs waits for the running export instead of running
// alongside it, and says so if the wait runs out.
func TestARequestedRefreshDoesNotRunAlongsideAnotherExport(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	old := exportPassLockWait
	exportPassLockWait = 30 * time.Millisecond
	t.Cleanup(func() { exportPassLockWait = old })
	holdExportPass(t, storage.BrainDir)

	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err == nil || !strings.Contains(out, exportWaitStatus) {
		t.Fatalf("expected a reported lock wait and timeout, got %v, %s", err, out)
	}
	if n := countCalls(runner, unreadableExplainKey()); n != 0 {
		t.Fatalf("the refresh asked Entire %d times while another export held the brain", n)
	}
}
