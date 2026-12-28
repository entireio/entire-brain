package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
// checkpoint remote, so every export takes routed discovery. The routed list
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
	setUnreadableFingerprint(runner, repoDir, "tip-1")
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

// advanceClock moves the clock every later export and status reads.
func advanceClock(opts *Options, by time.Duration) {
	at := opts.Now().Add(by)
	opts.Now = func() time.Time { return at }
}

func unreadableExplainKey() string {
	return fakeCommandKey("entire", "checkpoint", "explain", "--json", unreadableRemoteID)
}

// setUnreadableFingerprint stands in for the checkpoint refs: a new tip is
// what a fetch or a new checkpoint looks like to the export.
func setUnreadableFingerprint(runner *fakeCommandRunner, repoDir, tip string) {
	runner.responses[fakeCommandKey("git", checkpointRefsFingerprintArgs(context.Background(), runner, repoDir)...)] = fakeCommandResponse{stdout: v1MainRef + " " + tip + "\n"}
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

// The defect, through the worker as launchd runs it: one checkpoint Entire
// cannot find made every delta export refuse the whole scope, so the worker
// relaunched on its backoff chain, each attempt re-running `checkpoint
// explain` (an SSH round trip per checkpoint) against a condition no retry
// changes. The worker must publish what it can read and stop relaunching.
func TestWorkerKeepsGoingPastACheckpointEntireCannotFind(t *testing.T) {
	opts, _, storage, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	launches := captureWorkerRelaunches(t)

	out, err := execute(t, newMemoryWorkerCommand(opts), "--once")
	if err != nil {
		t.Fatalf("worker: %v\n%s", err, out)
	}
	if strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("one unreadable checkpoint failed the whole prepass: %s", out)
	}
	if relaunches := prepassRelaunches(*launches); len(relaunches) > 0 {
		t.Fatalf("worker scheduled a prepass retry for a failure no retry can fix: %+v", relaunches)
	}
	if !manifestSessionIDs(t, storage.BrainDir)["session-one"] {
		t.Fatal("the readable checkpoint's session was not published")
	}
	ledger := loadUnreadableCheckpoints(storage.BrainDir)
	if _, ok := ledger.Checkpoints[unreadableRemoteID]; !ok {
		t.Fatalf("the unreadable checkpoint was not recorded: %+v", ledger)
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

// Each unattended pass used to ask again — about four SSH connections per
// checkpoint, a 1Password approval every few minutes. While the checkpoint
// refs have not moved nothing can have arrived that would change "not found".
func TestUnattendedPassesDoNotAskAgainWhileCheckpointRefsAreUnchanged(t *testing.T) {
	opts, repoDir, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)

	runWorkerOnce(t, opts)
	runWorkerOnce(t, opts)
	if _, err := watchShortTermDelta(context.Background(), &cobra.Command{}, opts, repoDir); err != nil {
		t.Fatalf("watch tick: %v", err)
	}
	// The watch daemon's consolidation runs the full refresh export phase,
	// just as unattended.
	refresh := watchDeterministicRefreshOptions(false)
	refresh.skipTranscriptSweep = true
	if _, err := runRefreshExportPhase(context.Background(), opts, refresh, false, nil); err != nil {
		t.Fatalf("watch consolidation export: %v", err)
	}
	if got := countCalls(runner, unreadableExplainKey()); got != 1 {
		t.Fatalf("asked Entire about the unreadable checkpoint %d times across four unattended passes, want 1", got)
	}
}

// New checkpoint data is the signal that the answer may have changed: a fetch
// that brings the missing ref in, or the host writing new checkpoints.
func TestMovedCheckpointRefsRetryAKnownUnreadableCheckpoint(t *testing.T) {
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)

	setUnreadableFingerprint(runner, repoDir, "tip-2")
	advanceClock(&opts, unreadableRetryWait(1))
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	runWorkerOnce(t, opts)

	if got := countCalls(runner, unreadableExplainKey()); got != 2 {
		t.Fatalf("moved refs must retry the checkpoint once: asked %d times, want 2", got)
	}
	// Its transcript is not local here, so a retry record may still tie its
	// session to it; what must go is the "unreadable" answer.
	if answered := loadUnreadableCheckpoints(storage.BrainDir).answered(); len(answered) != 0 {
		t.Fatalf("a checkpoint that now reads is still recorded as unreadable: %+v", answered)
	}
	if notice := statusUnreadableCheckpoints(storage.BrainDir, opts.Now().UTC()); notice != nil {
		t.Fatalf("status still counts a checkpoint that now reads: %+v", notice)
	}
}

// A refresh the user runs is the other signal: they are asking for it now.
func TestManualRefreshRetriesAKnownUnreadableCheckpoint(t *testing.T) {
	opts, _, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)

	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err != nil {
		t.Fatalf("manual refresh: %v\n%s", err, out)
	}
	if got := countCalls(runner, unreadableExplainKey()); got != 2 {
		t.Fatalf("a manual refresh must ask again regardless of the refs: asked %d times, want 2", got)
	}
}

// A network failure can clear by itself, so it keeps the backoff chain and is
// never recorded as unreadable.
func TestNetworkFailureStillBacksOff(t *testing.T) {
	opts, _, storage, _ := unreadableCheckpointFixture(t, hostCLIFailure("ssh: Could not resolve hostname github.com: nodename nor servname provided, or not known\nfatal: Could not read from remote repository.\n"))
	launches := captureWorkerRelaunches(t)

	out := runWorkerOnce(t, opts)
	if !strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("a network failure must still fail the prepass: %s", out)
	}
	if relaunches := prepassRelaunches(*launches); len(relaunches) != 1 || relaunches[0].failures != 1 {
		t.Fatalf("a network failure must schedule the first backoff retry: %+v", *launches)
	}
	if ledger := loadUnreadableCheckpoints(storage.BrainDir); len(ledger.Checkpoints) != 0 {
		t.Fatalf("a network failure was recorded as unreadable: %+v", ledger)
	}
}

// An auth denial is not permanent — the key comes back, the agent unlocks —
// so it keeps the backoff. But every further read would raise the same
// prompt, so the pass stops asking at the first denial.
func TestAuthDenialStopsThePassAndBacksOff(t *testing.T) {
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
	launches := captureWorkerRelaunches(t)

	out := runWorkerOnce(t, opts)
	if asked := countCalls(runner, unreadableExplainKey()) + countCalls(runner, otherKey); asked != 1 {
		t.Fatalf("kept asking after an auth denial: %d reads, want 1", asked)
	}
	if !strings.Contains(out, `"prepass_failed": true`) || !strings.Contains(out, "refused credentials") {
		t.Fatalf("an auth denial must fail the prepass and say so: %s", out)
	}
	if relaunches := prepassRelaunches(*launches); len(relaunches) != 1 {
		t.Fatalf("an auth denial must keep the backoff chain: %+v", *launches)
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
	runWorkerOnce(t, opts)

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
	runWorkerOnce(t, opts)

	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[
  {"checkpoint_id":"` + readableRemoteID + `","is_logs_only":true},
  {"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}
]`}
	runWorkerOnce(t, opts)
	if notice := statusUnreadableCheckpoints(storage.BrainDir, opts.Now().UTC()); notice != nil {
		t.Fatalf("status still counts a checkpoint Entire no longer lists: %+v", notice)
	}
}

// After the refs move, the retry of a recorded checkpoint can fail for a
// reason that clears by itself. That is no answer about the checkpoint, so
// once the network or the credential is back, the next pass must ask again,
// without waiting.
func TestARetryThatFailsTransientlyIsAskedAgainOnTheNextPass(t *testing.T) {
	opts, repoDir, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)

	setUnreadableFingerprint(runner, repoDir, "tip-2")
	advanceClock(&opts, unreadableRetryWait(1))
	runner.responses[unreadableExplainKey()] = hostCLIFailure("ssh: Could not resolve hostname github.com\n")
	runWorkerOnce(t, opts)

	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	runWorkerOnce(t, opts)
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
			opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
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

			// A real export publishes both checkpoints while both are local.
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
			setUnreadableFingerprint(runner, repoDir, "tip-2")
			unattended("first export after the checkpoint turned unreadable")
			assertVisible(false)
			unattended("next export, refs unchanged")
			setUnreadableFingerprint(runner, repoDir, "tip-3")
			advanceClock(&opts, unreadableRetryWait(1))
			unattended("export after the refs moved, still unreadable")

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
			setUnreadableFingerprint(runner, repoDir, "tip-4")
			advanceClock(&opts, unreadableRetryWait(2))
			if out := runWorkerOnce(t, opts); !strings.Contains(out, `"prepass_failed": true`) {
				t.Fatalf("a transient failure must refuse the export: %s", out)
			}

			// Then it turns unreadable again. Its session must still be a
			// member: the refused export replaced nothing.
			runner.responses[readableKey] = readable
			runner.responses[unreadableExplainKey()] = checkpointNotFound
			listBoth("")
			setUnreadableFingerprint(runner, repoDir, "tip-5")
			unattended("export after a refused pass, unreadable again")
			assertVisible(false)

			// The files come back before the next remote retry is due.
			reads := countCalls(runner, unreadableExplainKey())
			setLocalCheckpoints(runner, map[string]string{unreadableLocalID: "session-one", unreadableRemoteID: "session-two"})
			listBoth(`,"session_ids":["session-two"]`)
			setUnreadableFingerprint(runner, repoDir, "tip-6")
			runWorkerOnce(t, opts)
			if countCalls(runner, unreadableExplainKey()) != reads {
				t.Fatal("local recovery triggered another remote read")
			}
			if _, pending := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID]; pending {
				t.Fatal("local recovery left the checkpoint on the retry list")
			}
			if !manifestSessionIDs(t, storage.BrainDir)["session-two"] {
				t.Fatal("the session did not return once its checkpoint read again")
			}
			assertVisible(true)
		})
	}
}

// Checkpoints sync through the remote the CLI elects, which need not be
// origin. A fetch through that remote is new checkpoint data like any other.
func TestAFetchThroughANonOriginCheckpointRemoteRetriesAKnownUnreadableCheckpoint(t *testing.T) {
	opts, repoDir, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	if err := os.WriteFile(filepath.Join(repoDir, ".entire", "settings.local.json"), []byte(`{"strategy_options":{"checkpoint_push_remote":"upstream"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner.responses[fakeCommandKey("git", "config", "--local", "--get-regexp", `^remote\..*\.url$`)] = fakeCommandResponse{stdout: "remote.origin.url https://github.com/entireio/cli.git\nremote.upstream.url https://github.com/upstream/cli.git\n"}
	fingerprintKey := fakeCommandKey("git", checkpointRefsFingerprintArgs(context.Background(), runner, repoDir)...)
	if !strings.Contains(fingerprintKey, "refs/remotes/upstream/entire/checkpoints/") {
		t.Fatalf("the fingerprint does not cover the elected checkpoint remote: %s", fingerprintKey)
	}
	runner.responses[fingerprintKey] = fakeCommandResponse{stdout: v1MainRef + " tip-1\n"}
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)

	runner.responses[fingerprintKey] = fakeCommandResponse{stdout: v1MainRef + " tip-1\nrefs/remotes/upstream/entire/checkpoints/v1 fetched\n"}
	advanceClock(&opts, unreadableRetryWait(1))
	runWorkerOnce(t, opts)
	if got := countCalls(runner, unreadableExplainKey()); got != 2 {
		t.Fatalf("a fetch through the checkpoint remote must retry the checkpoint: asked %d times, want 2", got)
	}
}

// The record describes checkpoints routed discovery skipped. Once the brain
// stops using routed discovery, no export updates it, so it must not outlive
// the switch as a status notice nothing can clear.
func TestLeavingRoutedDiscoveryClearsTheUnreadableNotice(t *testing.T) {
	opts, repoDir, storage, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)
	if statusUnreadableCheckpoints(storage.BrainDir, opts.Now().UTC()) == nil {
		t.Fatal("setup did not record the unreadable checkpoint")
	}

	if err := os.WriteFile(filepath.Join(repoDir, ".entire", "settings.json"), []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire"); err != nil {
		t.Fatalf("refresh: %v\n%s", err, out)
	}
	if notice := statusUnreadableCheckpoints(storage.BrainDir, opts.Now().UTC()); notice != nil {
		t.Fatalf("a direct export left the routed notice behind: %+v", notice)
	}
}

// Nothing readable: "not found" can be a fetch that failed, which can clear,
// so the worker keeps its backoff, but its retries skip the recorded
// checkpoint and make no SSH connection for it.
func TestEveryListedCheckpointUnreadableBacksOffWithoutAskingAgain(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[{"checkpoint_id":"` + unreadableRemoteID + `","is_logs_only":true}]`}
	// No local checkpoint store at all, so nothing is readable from here.
	runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", v1MainRef, v1OriginRef)] = fakeCommandResponse{}
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", "--name-only", v1MainRef)] = fakeCommandResponse{}
	runner.responses[fakeCommandKey("git", "ls-tree", "-r", v1MainRef)] = fakeCommandResponse{}
	launches := captureWorkerRelaunches(t)

	for range 2 {
		if out := runWorkerOnce(t, opts); !strings.Contains(out, `"prepass_failed": true`) {
			t.Fatalf("an export that published nothing must fail the prepass: %s", out)
		}
	}
	if relaunches := prepassRelaunches(*launches); len(relaunches) != 2 {
		t.Fatalf("an all-unreadable catalog must keep the backoff chain: %+v", *launches)
	}
	if got := countCalls(runner, unreadableExplainKey()); got != 1 {
		t.Fatalf("backoff retries asked Entire about the recorded checkpoint again: %d reads, want 1", got)
	}
	if statusUnreadableCheckpoints(storage.BrainDir, opts.Now().UTC()) == nil {
		t.Fatal("the checkpoint was not recorded for status")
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
func TestStatusNamesUnreadableCheckpointsAndTheRemedy(t *testing.T) {
	opts, repoDir, _, _ := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)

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
	notBefore := opts.Now().UTC().Add(unreadableRetryWait(1)).Format(time.RFC3339)
	if !strings.Contains(string(data), `"not_before":"`+notBefore+`"`) {
		t.Fatalf("status --json does not say when the checkpoint may be asked about again (%s): %s", notBefore, data)
	}
	text := renderStatusShortPlain(t, report)
	for _, want := range []string{"unreadable", unreadableRemoteID, "checkpoint not found", "checkpoint explain", "refresh", "not asked again before " + notBefore} {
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

// A CLI that reports codes no longer calls a failed fetch "not found". The
// checkpoint may exist, but asking again before its wait has passed or the
// user refreshes costs the same SSH connections for the same answer, exactly
// as the older CLI's "not found" did.
func TestACodedFetchFailureIsRecordedAndTheRestPublished(t *testing.T) {
	opts, _, storage, runner := unreadableCheckpointFixture(t, hostCLICodedFailure("fetch_failed", codedFetchFailedStderr))
	launches := captureWorkerRelaunches(t)

	out := runWorkerOnce(t, opts)
	if strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("a coded fetch failure refused the whole export: %s", out)
	}
	if relaunches := prepassRelaunches(*launches); len(relaunches) > 0 {
		t.Fatalf("a coded fetch failure scheduled a backoff retry: %+v", relaunches)
	}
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
	launches := captureWorkerRelaunches(t)

	out := runWorkerOnce(t, opts)
	if asked := countCalls(runner, unreadableExplainKey()) + countCalls(runner, otherKey); asked != 1 {
		t.Fatalf("kept asking after an auth denial: %d reads, want 1", asked)
	}
	if strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("a coded auth denial refused the whole export: %s", out)
	}
	if relaunches := prepassRelaunches(*launches); len(relaunches) > 0 {
		t.Fatalf("a coded auth denial scheduled a backoff retry: %+v", relaunches)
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
			runWorkerOnce(t, opts)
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
// export, then makes session-two's checkpoint unreadable with the refs moved.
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
	setUnreadableFingerprint(runner, repoDir, "tip-2")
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

	if out := runWorkerOnce(t, opts); !strings.Contains(out, `"prepass_failed": true`) {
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
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	ctx := context.Background()
	state := loadUnreadableCheckpointState(ctx, runner, repoDir, storage.BrainDir, true, true, opts.Now().UTC())

	// The other export, finishing first.
	now := opts.Now().UTC()
	concurrent := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: state.fingerprint, Checkpoints: map[string]unreadableCheckpointRecord{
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
			if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
				t.Fatalf("setup: the worker failed its prepass: %s", out)
			}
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
	opts, repoDir, storage, runner := publishBothThenLoseOne(t)
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("setup: the worker failed its prepass: %s", out)
	}

	// Entire reads the metadata again; the transcript is still not local.
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	setUnreadableFingerprint(runner, repoDir, "tip-3")
	advanceClock(&opts, unreadableRetryWait(1))
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("metadata reads again: the worker failed its prepass: %s", out)
	}
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("metadata reads again: session-two is not carried as unavailable")
	}

	// Then it turns unreadable again.
	runner.responses[unreadableExplainKey()] = checkpointNotFound
	setUnreadableFingerprint(runner, repoDir, "tip-4")
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("unreadable again: the worker failed its prepass: %s", out)
	}
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("a session that was only ever unavailable since recovery was lost when its checkpoint turned unreadable again")
	}
}

// A partial export after the refs moved has not asked about the recorded
// checkpoints it did not list. Carrying them forward under the new refs
// would let unattended passes skip them, once their wait has passed, although
// the refs changed since they were last asked about.
func TestAPartialExportAfterTheRefsMovedLeavesUnlistedCheckpointsToBeAskedAgain(t *testing.T) {
	opts, repoDir, _, runner := publishBothThenLoseOne(t)
	runWorkerOnce(t, opts)
	before := countCalls(runner, unreadableExplainKey())

	setUnreadableFingerprint(runner, repoDir, "tip-3")
	runner.responses[fakeRoutedCheckpointListKey("entire", false)] = fakeCommandResponse{stdout: `[{"checkpoint_id":"` + unreadableLocalID + `","is_logs_only":true,"session_ids":["session-one"]}]`}
	if out, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire", "--scope", "branch"); err != nil {
		t.Fatalf("branch refresh: %v\n%s", err, out)
	}
	runWorkerOnce(t, opts)
	if got := countCalls(runner, unreadableExplainKey()); got != before {
		t.Fatalf("a partial export cut the recorded checkpoint's wait short: %d reads, want %d", got, before)
	}
	advanceClock(&opts, unreadableRetryWait(1))
	runWorkerOnce(t, opts)
	if got := countCalls(runner, unreadableExplainKey()); got != before+1 {
		t.Fatalf("after the refs moved, the worker skipped a checkpoint only a partial export had seen: %d reads, want %d", got, before+1)
	}
}

// A session can become unavailable for want of its transcript while its
// checkpoint still reads, before any read of that checkpoint has failed. If
// the checkpoint later turns unreadable, the manifest no longer serves the
// session, so only a record made when it went unavailable still ties it to
// that checkpoint.
func TestASessionUnavailableBeforeItsCheckpointTurnsUnreadableKeepsItsFacts(t *testing.T) {
	opts, repoDir, storage, runner := publishBothThenLoseOne(t)
	// The checkpoint still reads; only its transcript is gone.
	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[{"session_id":"session-two","branch":"main"}]}`,
	}
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("transcript missing: the worker failed its prepass: %s", out)
	}
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("setup: session-two was not published as unavailable")
	}

	runner.responses[unreadableExplainKey()] = checkpointNotFound
	setUnreadableFingerprint(runner, repoDir, "tip-3")
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("unreadable: the worker failed its prepass: %s", out)
	}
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
	ledger := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: "refs", Checkpoints: map[string]unreadableCheckpointRecord{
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
	if out := runWorkerOnce(t, opts); !strings.Contains(out, `"prepass_failed": true`) {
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
	runWorkerOnce(t, opts)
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
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	ctx := context.Background()
	state := loadUnreadableCheckpointState(ctx, runner, repoDir, storage.BrainDir, true, true, opts.Now().UTC())

	now := opts.Now().UTC()
	concurrent := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: state.fingerprint, Checkpoints: map[string]unreadableCheckpointRecord{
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
	opts, repoDir, storage, runner := publishBothThenLoseOne(t)
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("setup: the worker failed its prepass: %s", out)
	}

	runner.responses[unreadableExplainKey()] = fakeCommandResponse{
		stdout: `{"checkpoint_id":"` + unreadableRemoteID + `","branch":"main","sessions":[]}`,
	}
	setUnreadableFingerprint(runner, repoDir, "tip-3")
	advanceClock(&opts, unreadableRetryWait(1))
	asked := countCalls(runner, unreadableExplainKey())
	if out := runWorkerOnce(t, opts); strings.Contains(out, `"prepass_failed": true`) {
		t.Fatalf("metadata reads again: the worker failed its prepass: %s", out)
	}
	if countCalls(runner, unreadableExplainKey()) == asked || !loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID].Retry {
		t.Fatalf("setup: the recorded checkpoint was not read again: %+v", loadUnreadableCheckpoints(storage.BrainDir))
	}
	if !unavailableSessionIDs(t, storage.BrainDir)["session-two"] {
		t.Fatal("a session its recovered checkpoint no longer names left the manifest while its record still holds it")
	}
}

// An export that skipped a recorded checkpoint must not undo another export
// that asked about it since and got something other than "unreadable": the
// checkpoint stays askable, and this export still carries its sessions.
func TestASkippedCopyDoesNotUndoAnotherExportsRetry(t *testing.T) {
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	ctx := context.Background()
	now := opts.Now().UTC()
	session := bmanifest.UnavailableSession{SessionID: "session-two", Branch: "main"}
	fingerprint := checkpointRefsFingerprint(ctx, runner, repoDir)
	answered := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: fingerprint, Checkpoints: map[string]unreadableCheckpointRecord{
		unreadableRemoteID: {Reason: "checkpoint not found", FirstSeen: now, LastSeen: now, Sessions: []bmanifest.UnavailableSession{session}},
	}}
	if err := saveUnreadableCheckpoints(ctx, storage.BrainDir, answered); err != nil {
		t.Fatal(err)
	}
	state := loadUnreadableCheckpointState(ctx, runner, repoDir, storage.BrainDir, true, true, opts.Now().UTC())
	toAsk := state.withoutSkipped([]checkpointListEntry{{CheckpointID: readableRemoteID, IsLogsOnly: true}, {CheckpointID: unreadableRemoteID, IsLogsOnly: true}}, nil)
	if len(toAsk) != 1 {
		t.Fatalf("setup: the recorded checkpoint was not skipped: %+v", toAsk)
	}

	// A manual refresh reads it meanwhile.
	retried := answered
	retried.Checkpoints = map[string]unreadableCheckpointRecord{unreadableRemoteID: {Reason: "checkpoint not found", FirstSeen: now, LastSeen: now, Sessions: []bmanifest.UnavailableSession{session}, Retry: true}}
	if err := saveUnreadableCheckpoints(ctx, storage.BrainDir, retried); err != nil {
		t.Fatal(err)
	}

	if err := state.save(ctx, toAsk, nil, now); err != nil {
		t.Fatal(err)
	}
	if !loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID].Retry {
		t.Fatal("the skipped copy overwrote another export's retry, so unattended passes skip a checkpoint that reads")
	}
	if carried := state.unavailableSessions(); !slices.Contains(carried, session) {
		t.Fatalf("the export skipped the checkpoint but does not carry its sessions: %+v", carried)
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
	if n := countCalls(runner, unreadableExplainKey()); n != 0 {
		t.Fatalf("the pass asked Entire %d times while another export held the brain", n)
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

// Every commit that writes a checkpoint moves the refs, so a ref move alone
// made unattended passes ask about every recorded checkpoint again. A
// checkpoint Entire could not find is asked about again only once its wait
// has passed and the refs have moved since it was last asked about, and the
// wait grows each time the answer stays the same.
func TestMovedRefsRetryACheckpointOnlyAfterItsWait(t *testing.T) {
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	asked := func() int { return countCalls(runner, unreadableExplainKey()) }
	runWorkerOnce(t, opts)

	setUnreadableFingerprint(runner, repoDir, "tip-2")
	runWorkerOnce(t, opts)
	if got := asked(); got != 1 {
		t.Fatalf("moved refs retried the checkpoint inside its wait: %d reads, want 1", got)
	}
	// The pass above skipped it under the new refs. They have still moved
	// since the checkpoint was last asked about.
	advanceClock(&opts, unreadableRetryWait(1))
	runWorkerOnce(t, opts)
	if got := asked(); got != 2 {
		t.Fatalf("refs that moved during the wait must retry the checkpoint once it has passed: %d reads, want 2", got)
	}
	if got := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID].Attempts; got != 2 {
		t.Fatalf("recorded %d attempts after two unreadable answers, want 2", got)
	}

	setUnreadableFingerprint(runner, repoDir, "tip-3")
	advanceClock(&opts, unreadableRetryWait(1))
	runWorkerOnce(t, opts)
	if got := asked(); got != 2 {
		t.Fatalf("the wait did not grow after a second unreadable answer: %d reads, want 2", got)
	}
	advanceClock(&opts, unreadableRetryWait(2)-unreadableRetryWait(1))
	runWorkerOnce(t, opts)
	if got := asked(); got != 3 {
		t.Fatalf("the checkpoint was not retried once its longer wait had passed: %d reads, want 3", got)
	}
}

// Time alone brings nothing in that could change "not found".
func TestAWaitThatPassedDoesNotRetryAMissingCheckpointWhileTheRefsAreUnchanged(t *testing.T) {
	opts, _, _, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	captureWorkerRelaunches(t)
	runWorkerOnce(t, opts)

	advanceClock(&opts, 48*time.Hour)
	runWorkerOnce(t, opts)
	if got := countCalls(runner, unreadableExplainKey()); got != 1 {
		t.Fatalf("asked again with the refs unchanged: %d reads, want 1", got)
	}
}

// A fetch that failed or was refused the key says nothing about whether the
// checkpoint exists, and the network or the key can come back without any
// ref moving. It is retried when its wait passes, refs moved or not.
func TestAnUnreachableCheckpointIsRetriedOnAGrowingWait(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer fakeCommandResponse
	}{
		{"fetch_failed", hostCLICodedFailure("fetch_failed", codedFetchFailedStderr)},
		{"auth_denied", hostCLICodedFailure("auth_denied", codedAuthDeniedStderr)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, _, runner := unreadableCheckpointFixture(t, tc.answer)
			captureWorkerRelaunches(t)
			asked := func() int { return countCalls(runner, unreadableExplainKey()) }
			runWorkerOnce(t, opts)

			advanceClock(&opts, unreadableRetryWait(1)-time.Minute)
			runWorkerOnce(t, opts)
			if got := asked(); got != 1 {
				t.Fatalf("retried inside the first wait: %d reads, want 1", got)
			}
			advanceClock(&opts, time.Minute)
			runWorkerOnce(t, opts)
			if got := asked(); got != 2 {
				t.Fatalf("not retried when the first wait passed with the refs unchanged: %d reads, want 2", got)
			}
			advanceClock(&opts, unreadableRetryWait(1))
			runWorkerOnce(t, opts)
			if got := asked(); got != 2 {
				t.Fatalf("the wait did not grow after a second failure: %d reads, want 2", got)
			}
			advanceClock(&opts, unreadableRetryWait(2)-unreadableRetryWait(1))
			runWorkerOnce(t, opts)
			if got := asked(); got != 3 {
				t.Fatalf("not retried when the second wait passed: %d reads, want 3", got)
			}
		})
	}
}

// A denial stops the pass at the first read, so a due retry of several
// denied checkpoints raises one prompt, and all of them wait again together.
func TestADueRetryOfDeniedCheckpointsAsksOnce(t *testing.T) {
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
	runWorkerOnce(t, opts)

	advanceClock(&opts, unreadableRetryWait(1))
	runWorkerOnce(t, opts)
	if asked := countCalls(runner, unreadableExplainKey()) + countCalls(runner, otherKey); asked != 2 {
		t.Fatalf("a due retry of two denied checkpoints made %d reads in all, want 2 (one per pass)", asked)
	}
	want := opts.Now().UTC().Add(unreadableRetryWait(2))
	ledger := loadUnreadableCheckpoints(storage.BrainDir)
	for _, id := range []string{otherID, unreadableRemoteID} {
		if got := ledger.Checkpoints[id].NotBefore; !got.Equal(want) {
			t.Fatalf("checkpoint %s waits until %s, want %s: %+v", id, got, want, ledger)
		}
	}
}

func TestUnreadableRetryWaitDoublesToADay(t *testing.T) {
	t.Parallel()
	for attempts, want := range map[int]time.Duration{
		0: time.Hour, 1: time.Hour, 2: 2 * time.Hour, 3: 4 * time.Hour, 5: 16 * time.Hour,
		6: 24 * time.Hour, 7: 24 * time.Hour, 64: 24 * time.Hour, 1 << 40: 24 * time.Hour,
	} {
		if got := unreadableRetryWait(attempts); got != want {
			t.Errorf("wait after %d attempts is %s, want %s", attempts, got, want)
		}
	}
}

// A checkpoint that read, or failed for a reason that clears, since its last
// unreadable answer has no run of failures behind it.
func TestAnUnreadableAnswerAfterAnyOtherOutcomeStartsTheWaitOver(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	failure := []checkpointReadFailure{{CheckpointID: unreadableRemoteID, Class: checkpointReadUnreadable, Reason: checkpointErrorFetchFailed}}
	asked := []checkpointListEntry{{CheckpointID: unreadableRemoteID}}
	ledger := nextUnreadableCheckpoints(unreadableCheckpoints{}, "tip-1", asked, failure, nil, nil, now)
	ledger = nextUnreadableCheckpoints(ledger, "tip-1", asked, failure, nil, nil, now)
	if got := ledger.Checkpoints[unreadableRemoteID].Attempts; got != 2 {
		t.Fatalf("two unreadable answers in a row recorded %d attempts, want 2", got)
	}
	ledger = nextUnreadableCheckpoints(ledger, "tip-1", asked, nil, nil, nil, now)
	if record := ledger.Checkpoints[unreadableRemoteID]; !record.Retry {
		t.Fatalf("a recorded checkpoint that read is not a retry record: %+v", record)
	}
	ledger = nextUnreadableCheckpoints(ledger, "tip-1", asked, failure, nil, nil, now)
	record := ledger.Checkpoints[unreadableRemoteID]
	if record.Attempts != 1 || !record.NotBefore.Equal(now.Add(unreadableRetryWait(1))) {
		t.Fatalf("the wait did not start over: %d attempts, not before %s", record.Attempts, record.NotBefore)
	}
}

// A record written before records carried their own wait and refs must keep
// its sessions and behave as it did: skipped while the refs it was saved
// under stand, asked about once they move.
func TestARecordWithoutAWaitIsSkippedOnlyWhileTheRefsStand(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"checkpoint not found", checkpointErrorFetchFailed, checkpointErrorAuthDenied} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			brainDir := t.TempDir()
			path := unreadableCheckpointsFile(brainDir)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			earlier := `{"version":1,"fingerprint":"tip-1","checkpoints":{"` + unreadableRemoteID + `":{"reason":"` + reason + `","first_seen":"2026-12-01T00:00:00Z","last_seen":"2026-12-01T00:00:00Z","sessions":[{"session_id":"session-two","branch":"main"}]}}}`
			if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
			ledger := loadUnreadableCheckpoints(brainDir)
			if sessions := ledger.Checkpoints[unreadableRemoteID].Sessions; len(sessions) != 1 || sessions[0].SessionID != "session-two" {
				t.Fatalf("the earlier record lost its sessions: %+v", ledger)
			}
			if _, skipped := ledger.skippable("tip-1", now)[unreadableRemoteID]; !skipped {
				t.Fatal("an earlier record was asked about again with the refs unchanged")
			}
			if _, skipped := ledger.skippable("tip-2", now)[unreadableRemoteID]; skipped {
				t.Fatal("an earlier record was skipped although the refs moved")
			}
			// A pass that skips it under other records' new refs must not make
			// it look asked about under them.
			next := nextUnreadableCheckpoints(ledger, "tip-1", nil, nil, ledger.skippable("tip-1", now), nil, now)
			next.Fingerprint = "tip-2"
			if _, skipped := next.skippable("tip-2", now)[unreadableRemoteID]; skipped {
				t.Fatal("an earlier record took on refs it was never asked about under")
			}

			// Saved by a pass that skipped it and loaded again, it is the same
			// record: sessions kept, still skipped only while the refs stand.
			if err := saveUnreadableCheckpoints(ctx, brainDir, nextUnreadableCheckpoints(ledger, "tip-1", nil, nil, ledger.skippable("tip-1", now), nil, now)); err != nil {
				t.Fatal(err)
			}
			reloaded := loadUnreadableCheckpoints(brainDir)
			if sessions := reloaded.Checkpoints[unreadableRemoteID].Sessions; len(sessions) != 1 || sessions[0].SessionID != "session-two" {
				t.Fatalf("the earlier record lost its sessions on a save: %+v", reloaded)
			}
			if _, skipped := reloaded.skippable("tip-1", now)[unreadableRemoteID]; !skipped {
				t.Fatal("an earlier record was asked about again after a save, with the refs unchanged")
			}
			if _, skipped := reloaded.skippable("tip-2", now)[unreadableRemoteID]; skipped {
				t.Fatal("an earlier record was skipped after a save although the refs moved")
			}
		})
	}
}

// A record written before records kept their own refs, by a pass that could
// not read the refs, was asked about under no known refs. An export that does
// not list its checkpoint saves the ledger under refs it can read, and those
// must not become the record's own.
func TestARecordWithoutAWaitOrKnownRefsIsAskedAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	brainDir := t.TempDir()
	path := unreadableCheckpointsFile(brainDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	earlier := `{"version":1,"checkpoints":{"` + unreadableRemoteID + `":{"reason":"` + checkpointErrorFetchFailed + `","first_seen":"2026-12-01T00:00:00Z","last_seen":"2026-12-01T00:00:00Z","sessions":[{"session_id":"session-two","branch":"main"}]}}}`
	if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ledger := loadUnreadableCheckpoints(brainDir)
	state := unreadableCheckpointState{brainDir: brainDir, previous: ledger, fingerprint: "tip-1"}
	if err := state.save(ctx, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	reloaded := loadUnreadableCheckpoints(brainDir)
	if sessions := reloaded.Checkpoints[unreadableRemoteID].Sessions; len(sessions) != 1 || sessions[0].SessionID != "session-two" {
		t.Fatalf("the earlier record lost its sessions on a save: %+v", reloaded)
	}
	if _, skipped := reloaded.skippable("tip-1", now.Add(48*time.Hour))[unreadableRemoteID]; skipped {
		t.Fatal("a record asked about under no known refs was skipped under refs it was never asked about under")
	}
}

// Whichever export asked last knows the current answer and its wait.
func TestMergingRecordsKeepsTheLatestAnswer(t *testing.T) {
	t.Parallel()
	seen := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	sessionOne := []bmanifest.UnavailableSession{{SessionID: "session-one", Branch: "main"}}
	sessionTwo := []bmanifest.UnavailableSession{{SessionID: "session-two", Branch: "main"}}
	unreadableAt := func(at time.Time, attempts int, fingerprint string) unreadableCheckpointRecord {
		return unreadableCheckpointRecord{Reason: checkpointErrorFetchFailed, FirstSeen: seen, LastSeen: at, Attempts: attempts, NotBefore: at.Add(unreadableRetryWait(attempts)), Fingerprint: fingerprint, Sessions: sessionOne}
	}
	readAt := func(at time.Time) unreadableCheckpointRecord {
		return unreadableCheckpointRecord{Reason: checkpointErrorNotFound, FirstSeen: seen, LastSeen: at, Retry: true, Fingerprint: "tip-1", Sessions: sessionTwo}
	}
	for name, tc := range map[string]struct {
		older, newer unreadableCheckpointRecord
	}{
		"unreadable after unreadable": {unreadableAt(seen, 1, "tip-1"), unreadableAt(seen.Add(time.Hour), 2, "tip-2")},
		"unreadable after a read":     {readAt(seen), unreadableAt(seen.Add(time.Hour), 1, "tip-2")},
		"a read after unreadable":     {unreadableAt(seen, 1, "tip-1"), readAt(seen.Add(time.Hour))},
		"a read at the same instant":  {unreadableAt(seen, 1, "tip-1"), readAt(seen)},
	} {
		for order, pair := range map[string][2]unreadableCheckpointRecord{"newer second": {tc.older, tc.newer}, "newer first": {tc.newer, tc.older}} {
			merged := mergeUnreadableLedgers(
				unreadableCheckpoints{Checkpoints: map[string]unreadableCheckpointRecord{unreadableRemoteID: pair[0]}},
				unreadableCheckpoints{Checkpoints: map[string]unreadableCheckpointRecord{unreadableRemoteID: pair[1]}},
			).Checkpoints[unreadableRemoteID]
			want := tc.newer
			if merged.Retry != want.Retry || merged.Reason != want.Reason || merged.Attempts != want.Attempts || !merged.NotBefore.Equal(want.NotBefore) || merged.Fingerprint != want.Fingerprint || !merged.LastSeen.Equal(want.LastSeen) {
				t.Errorf("%s, %s: merged record is not the later answer: %+v", name, order, merged)
			}
			if len(mergeUnavailableSessions(merged.Sessions, tc.older.Sessions, tc.newer.Sessions)) != len(merged.Sessions) {
				t.Errorf("%s, %s: merged record lost a session: %+v", name, order, merged.Sessions)
			}
		}
	}
}

// A recorded checkpoint that reads again is marked for another ask at the
// time of that read, so a merge can tell it from an answer given before or
// after it.
func TestAReadOfARecordedCheckpointIsTimed(t *testing.T) {
	t.Parallel()
	seen := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	previous := unreadableCheckpoints{Checkpoints: map[string]unreadableCheckpointRecord{unreadableRemoteID: {Reason: checkpointErrorFetchFailed, FirstSeen: seen, LastSeen: seen, Attempts: 1, NotBefore: seen.Add(time.Hour), Fingerprint: "tip-1"}}}
	read := seen.Add(2 * time.Hour)
	record := nextUnreadableCheckpoints(previous, "tip-1", []checkpointListEntry{{CheckpointID: unreadableRemoteID}}, nil, nil, nil, read).Checkpoints[unreadableRemoteID]
	if !record.Retry || !record.LastSeen.Equal(read) {
		t.Fatalf("a recorded checkpoint that read again is not a retry timed at the read: %+v", record)
	}
}

// A checkpoint asked about while the refs could not be read was asked about
// under no known refs. A later pass that skips it inside its wait saves the
// record under refs that can be read, and those must not become its own:
// once the wait passes it is asked about again.
func TestARecordMadeWithoutReadableRefsIsAskedAgainAfterItsWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	brainDir := t.TempDir()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	failure := []checkpointReadFailure{{CheckpointID: unreadableRemoteID, Class: checkpointReadUnreadable, Reason: "checkpoint not found"}}
	asked := []checkpointListEntry{{CheckpointID: unreadableRemoteID}}
	if err := saveUnreadableCheckpoints(ctx, brainDir, nextUnreadableCheckpoints(unreadableCheckpoints{}, "", asked, failure, nil, nil, now)); err != nil {
		t.Fatal(err)
	}

	// Inside the wait, with the refs readable again.
	ledger := loadUnreadableCheckpoints(brainDir)
	skipped := ledger.skippable("tip-1", now.Add(10*time.Minute))
	if _, ok := skipped[unreadableRemoteID]; !ok {
		t.Fatal("setup: the record was not skipped inside its wait")
	}
	if err := saveUnreadableCheckpoints(ctx, brainDir, nextUnreadableCheckpoints(ledger, "tip-1", nil, nil, skipped, nil, now.Add(10*time.Minute))); err != nil {
		t.Fatal(err)
	}

	after := now.Add(unreadableRetryWait(1))
	if _, skipped := loadUnreadableCheckpoints(brainDir).skippable("tip-1", after)[unreadableRemoteID]; skipped {
		t.Fatal("a checkpoint last asked about under unreadable refs was skipped under refs it was never asked about under")
	}
}

// An export that skips a recorded checkpoint holds the record as it loaded
// it. If another export asked about the checkpoint meanwhile and got
// "unreadable" again, that later answer sets the wait, not the earlier copy.
func TestSavingASkippedRecordKeepsALaterAnswerFromAnotherExport(t *testing.T) {
	opts, repoDir, storage, runner := unreadableCheckpointFixture(t, checkpointNotFound)
	ctx := context.Background()
	now := opts.Now().UTC()
	earlier := unreadableCheckpointRecord{Reason: "checkpoint not found", FirstSeen: now.Add(-30 * time.Minute), LastSeen: now.Add(-30 * time.Minute), Attempts: 1, NotBefore: now.Add(30 * time.Minute), Fingerprint: "other-refs"}
	if err := saveUnreadableCheckpoints(ctx, storage.BrainDir, unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{unreadableRemoteID: earlier}}); err != nil {
		t.Fatal(err)
	}
	state := loadUnreadableCheckpointState(ctx, runner, repoDir, storage.BrainDir, true, true, now)
	listed := []checkpointListEntry{{CheckpointID: unreadableRemoteID, IsLogsOnly: true}}
	if toAsk := state.withoutSkipped(listed, nil); len(toAsk) != 0 {
		t.Fatalf("setup: the record inside its wait was not skipped: %+v", toAsk)
	}

	// The other export, which saw the refs move after its own longer look.
	later := earlier
	later.LastSeen, later.Attempts, later.NotBefore, later.Fingerprint = now, 2, now.Add(unreadableRetryWait(2)), state.fingerprint
	if err := saveUnreadableCheckpoints(ctx, storage.BrainDir, unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: state.fingerprint, Checkpoints: map[string]unreadableCheckpointRecord{unreadableRemoteID: later}}); err != nil {
		t.Fatal(err)
	}

	if err := state.save(ctx, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	got := loadUnreadableCheckpoints(storage.BrainDir).Checkpoints[unreadableRemoteID]
	if got.Attempts != 2 || !got.NotBefore.Equal(later.NotBefore) || got.Fingerprint != state.fingerprint {
		t.Fatalf("the save put back the wait as this export loaded it: %+v", got)
	}
}

func TestSlowHostSkipPreservesRetryDelay(t *testing.T) {
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	prior := unreadableCheckpointRecord{
		Reason: "checkpoint not found", Attempts: 4, NotBefore: now.Add(8 * time.Hour),
		Fingerprint: "previous", FirstSeen: now.Add(-time.Hour), LastSeen: now,
		Sessions: []bmanifest.UnavailableSession{{SessionID: "recover"}},
	}
	old := unreadableCheckpoints{Checkpoints: map[string]unreadableCheckpointRecord{unreadableRemoteID: prior}}
	failure := checkpointReadFailure{CheckpointID: unreadableRemoteID, Err: errCheckpointDetailBreakerOpen, Class: classifyCheckpointReadFailure(errCheckpointDetailBreakerOpen)}
	next := nextUnreadableCheckpoints(old, "changed", []checkpointListEntry{{CheckpointID: unreadableRemoteID}}, []checkpointReadFailure{failure}, nil, nil, now.Add(time.Minute))
	got, ok := next.skippable("changed", now.Add(7*time.Hour))[unreadableRemoteID]
	if !ok || got.Attempts != prior.Attempts || !got.NotBefore.Equal(prior.NotBefore) || got.Fingerprint != prior.Fingerprint || !got.LastSeen.Equal(prior.LastSeen) || !slices.Equal(got.Sessions, prior.Sessions) {
		t.Fatalf("slow host skip changed the previous answer: %+v", next.Checkpoints)
	}
	if _, ok := next.skippable("changed", prior.NotBefore)[unreadableRemoteID]; ok {
		t.Fatal("the skipped read extended the previous wait")
	}
}

func TestStatusAfterCheckpointRetryDelay(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	missing := unreadableCheckpointRecord{Reason: "checkpoint not found", Attempts: 1, NotBefore: now, Fingerprint: "tip"}
	fetch := unreadableCheckpointRecord{Reason: checkpointErrorFetchFailed, Attempts: 1, NotBefore: now, Fingerprint: "tip"}
	legacy := unreadableCheckpointRecord{Reason: checkpointErrorAuthDenied}
	for _, tc := range []struct {
		name    string
		records []unreadableCheckpointRecord
		want    string
	}{
		{"missing", []unreadableCheckpointRecord{missing}, "skipped while checkpoint refs are unchanged"},
		{"legacy", []unreadableCheckpointRecord{legacy}, "skipped while checkpoint refs are unchanged"},
		{"fetch", []unreadableCheckpointRecord{fetch}, "next pass"},
		{"mixed", []unreadableCheckpointRecord{missing, fetch}, "1 skipped while checkpoint refs are unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ledger := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: "tip", Checkpoints: map[string]unreadableCheckpointRecord{}}
			for i, record := range tc.records {
				ledger.Checkpoints[fmt.Sprint(i)] = record
			}
			if err := saveUnreadableCheckpoints(t.Context(), dir, ledger); err != nil {
				t.Fatal(err)
			}
			if got := statusUnreadableCheckpoints(dir, now).notice(); !strings.Contains(got, tc.want) {
				t.Fatalf("notice = %q, want %q", got, tc.want)
			}
		})
	}
}
