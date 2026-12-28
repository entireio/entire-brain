package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
	"github.com/entireio/entire-brain/internal/cli/workspace"
	"github.com/spf13/cobra"
)

// The setup budget applies only to the detached historical import.
func TestBackfillBudgetDoesNotEnableDaemonExtraction(t *testing.T) {
	for _, budget := range []int{0, 25, 42} {
		opts := defaultSetupOptions()
		opts.backfillBudget = budget
		args := strings.Join(setupBackfillPlanFor(Options{}, opts, "codex", t.TempDir(), t.TempDir()).Args, " ")
		if strings.Contains(args, "--max-sessions") != (budget > 0) || strings.Join(brainWatchDaemonArgs(opts), " ") != "workspace watch" {
			t.Fatalf("budget=%d, args=%s", budget, args)
		}
	}
}

// TestNegativeBackfillBudgetIsNotUnlimited: -1 is a typo, and reading it as the
// documented 0 ("unlimited") spends the whole corpus on a mistyped flag — in the
// detached backfill.
func TestNegativeBackfillBudgetIsNotUnlimited(t *testing.T) {
	t.Parallel()
	setupOpts := defaultSetupOptions()
	setupOpts.backfillBudget = -1

	plan := setupBackfillPlanFor(Options{}, setupOpts, "codex", t.TempDir(), t.TempDir())
	if !strings.Contains(strings.Join(plan.Args, " "), "--max-sessions") {
		t.Fatalf("--backfill-budget -1 produced an UNCAPPED distill argv: %v", plan.Args)
	}
	if got := setupResolvedBackfillBudget(setupOpts); got != setupDefaultBackfillBudget {
		t.Fatalf("negative budget resolved to %d", got)
	}
}

// TestSetupResolvesTheAgentBeforePlanningTheDaemon is the end-to-end half: the
// plan is built BEFORE the backfill phase, so an agent resolved inside that
// phase reached the detached child and never the unit installed for months.
func TestSetupResolvesTheAgentBeforePlanningTheDaemon(t *testing.T) {
	f := newSetupTestFixture(t, "s1")
	rec := &recordedSetup{agent: "claude-code"}
	steps := rec.steps(f)
	inner := steps.plan
	var planned []string
	steps.plan = func(so setupCommandOptions) (daemonPlan, error) {
		planned = brainWatchDaemonArgs(so)
		return inner(so)
	}

	opts := defaultSetupOptions() // agent "auto", exactly as a bare `setup` runs
	// The fact phase asks before it spends; a test with no terminal consents
	// by flag, exactly as a CI run must.
	opts.yes = true
	out := &bytes.Buffer{}
	if err := runSetup(context.Background(), setupTestCommand(t, out, opts), f.opts, opts, f.repoDir, steps); err != nil {
		t.Fatalf("runSetup: %v", err)
	}

	// The resolved agent no longer rides in the unit's argv — the unit is
	// machine-wide and carries nothing per-repo — so the assertion is on the
	// machine watch plan the daemon reads instead. What matters is unchanged:
	// the agent must be resolved BEFORE the daemon is planned, or the daemon
	// gets watch's "codex" default no matter what setup detected and paid with.
	if got := strings.Join(planned, " "); got != "workspace watch" {
		t.Fatalf("the installed argv must carry nothing per-repo, got %q", got)
	}
	plan, err := loadSetupWatchPlan(f.env)
	if err != nil {
		t.Fatalf("load watch plan: %v", err)
	}
	entry, ok := plan.entry(opts.workspace)
	if !ok {
		t.Fatalf("setup registered no workspace for the daemon to watch: %+v", plan.Workspaces)
	}
	if entry.Agent != "claude-code" {
		t.Fatalf("the daemon does not use the agent setup resolved and paid with: %+v", entry)
	}
	if got := strings.Join(rec.spawned.Args, " "); !strings.Contains(got, "--agent claude-code") {
		t.Fatalf("the detached backfill must still use the resolved agent: %s", got)
	}
}

// TestSetupOmitsTheAgentWhenNoneWasResolved: a machine with no agent CLI must
// not pin the daemon to the literal "none" — one may be installed tomorrow.
func TestSetupOmitsTheAgentWhenNoneWasResolved(t *testing.T) {
	t.Parallel()
	setupOpts := defaultSetupOptions()
	setupOpts.agent = "none"
	if args := strings.Join(brainWatchDaemonArgs(setupOpts), " "); strings.Contains(args, "--agent") {
		t.Fatalf("an unresolved agent must not be pinned into the unit: %s", args)
	}
}

// --- the workspace name that crash-loops a KeepAlive unit ----------------

// TestInvalidWorkspaceIsRejectedBeforeAnythingIsInstalled: --workspace was
// validated only inside registerRepoInWorkspace, whose failure setup downgrades
// to a warning so one bad source never costs the whole run — and the daemon was
// installed afterwards regardless. The result was a machine-wide
// KeepAlive/Restart=always unit running `workspace watch <name the CLI
// rejects>`, exiting immediately, restarted every 60s forever, while setup
// exited 0.
func TestInvalidWorkspaceIsRejectedBeforeAnythingIsInstalled(t *testing.T) {
	f := newSetupTestFixture(t)
	rec := &recordedSetup{}
	opts := defaultSetupOptions()
	opts.workspace = "my ws"

	err := runSetup(context.Background(), setupTestCommand(t, &bytes.Buffer{}, opts), f.opts, opts, f.repoDir, rec.steps(f))
	if err == nil {
		t.Fatal("setup exited 0 for a workspace name the CLI rejects")
	}
	if !strings.Contains(err.Error(), "--workspace") {
		t.Fatalf("the error must name the flag the user has to fix, got %v", err)
	}
	if rec.installCalls != 0 {
		t.Fatalf("a crash-looping watcher was installed anyway (%d install calls)", rec.installCalls)
	}
	if rec.instantCalls != 0 {
		t.Fatal("a name the CLI rejects must cost nothing: rejection belongs before the first phase")
	}
}

// --- the never-abort hole in the instant phase ---------------------------

// TestBestEffortRefreshReportsTheSeedProbeFailure: seedRefreshNeeded's error was
// returned RAW, never through stage(), so a best-effort refresh still aborted.
// It fires on the RE-RUN path — a repo that already has a seed and whose `git
// rev-parse HEAD` fails (unborn branch, interrupted git state, git missing from
// a daemon's PATH). setup's instant phase then reported ZERO components, so
// instant.json was never written, status and doctor could not name the reason,
// and the workspace, the daemon and the backfill were all skipped.
func TestBestEffortRefreshReportsTheSeedProbeFailure(t *testing.T) {
	f := newSetupTestFixture(t)

	if err := os.MkdirAll(f.storage.BrainDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := exportManifest{
		SchemaVersion: bmanifest.SchemaVersion,
		GeneratedAt:   setupTestNow,
		DefaultBranch: "main",
		Sources: &brainSources{
			Seed: &seedSourceManifest{GeneratedAt: setupTestNow, Commit: "deadbeef", WorktreeMode: "commit", SummaryPath: "seed/SEED.md"},
		},
	}
	if err := writeBrainManifestAndReadme(f.storage.BrainDir, manifest); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	var reported []string
	sub := &cobra.Command{}
	sub.SetContext(context.Background())
	sub.SetOut(io.Discard)
	sub.SetErr(io.Discard)

	// The fake runner errors on any command it was not given, which is exactly
	// what an unresolvable HEAD produces for real.
	err := runRefresh(context.Background(), sub, f.opts, refreshCommandOptions{
		outputDir:       defaultExportDir,
		checkpointLimit: defaultCheckpointLimit,
		entireBinary:    "entire",
		graphBinary:     "entire",
		scope:           exportScopeAll,
		semantic:        true,
		bestEffort:      true,
		component:       func(name string, _ error) { reported = append(reported, name) },
	})
	if err != nil && len(reported) == 0 {
		t.Fatalf("best-effort refresh aborted with ZERO components reported: %v\nsetup would exit non-zero, write no instant.json, and skip the workspace, the daemon and the backfill", err)
	}
	if !pr89Contains(reported, brainComponentSeed) {
		t.Fatalf("a freshness probe that could not run is a failed SEED source and must be reported as one, got %v", reported)
	}
}

func pr89Contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// --- corrupt setup.json must not retire another repo's daemon ------------

// TestSetupRefusesAnUnreadableSetupRecord: an unparseable setup.json read as
// "never set up, here are the defaults", so every path that acts on a PREVIOUS
// daemon identity acted on the DEFAULT one — and `--uninstall-daemon` removed
// the machine-wide watcher every other repo depends on.
func TestSetupRefusesAnUnreadableSetupRecord(t *testing.T) {
	f := newSetupTestFixture(t)
	stateDir := filepath.Dir(f.storage.HeadPath)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, setupRecordFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := &recordedSetup{}
	opts := defaultSetupOptions()
	opts.uninstallDaemon = true
	err := runSetup(context.Background(), setupTestCommand(t, &bytes.Buffer{}, opts), f.opts, opts, f.repoDir, rec.steps(f))
	if err == nil {
		t.Fatal("an unreadable setup record must not be read as 'never set up'")
	}
	if rec.uninstallCalls != 0 {
		t.Fatalf("the DEFAULT watcher (another repo's) was uninstalled on a corrupt record: %d calls", rec.uninstallCalls)
	}
	if _, _, recordErr := setupOptionsFromRecord(stateDir); recordErr == nil {
		t.Fatal("setupOptionsFromRecord must distinguish corrupt from absent")
	}
	if _, existed, recordErr := setupOptionsFromRecord(t.TempDir()); existed || recordErr != nil {
		t.Fatalf("an absent record is not an error: existed=%v err=%v", existed, recordErr)
	}
}

// --- coverage the mutation survey proved was missing ---------------------

// TestBrainWatchDaemonPlanTargetsTheHostOS closes a hole big enough to disable
// the whole feature silently: every runSetup test injects steps.plan, so
// brainWatchDaemonPlan's ONE read of runtime.GOOS was executed by nothing.
// Pinning it to "windows" — which makes setup install nothing, forever, on every
// machine — left all 635 package tests passing.
func TestBrainWatchDaemonPlanTargetsTheHostOS(t *testing.T) {
	f := newSetupTestFixture(t)
	setupOpts := defaultSetupOptions()

	got, gotErr := brainWatchDaemonPlan(f.opts, setupOpts)
	want, wantErr := brainWatchDaemonPlanFor(runtime.GOOS, f.opts, setupOpts)

	if (gotErr == nil) != (wantErr == nil) {
		t.Fatalf("brainWatchDaemonPlan must plan for the HOST os (%s): err=%v, host err=%v", runtime.GOOS, gotErr, wantErr)
	}
	if gotErr != nil {
		return
	}
	if got.Manager != want.Manager || got.Label != want.Label || got.UnitPath != want.UnitPath || got.Contents != want.Contents {
		t.Fatalf("brainWatchDaemonPlan planned for a different OS than %s:\n got %+v\nwant %+v", runtime.GOOS, got, want)
	}
	if got.Manager == daemonManagerUnsupported && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
		t.Fatalf("%s must be a supported daemon host, got %q", runtime.GOOS, got.Manager)
	}
}

// --- a window burned on a pass that never ran ---------------------------

func TestWorkspaceRegistrationKeepsAMemberName(t *testing.T) {
	f := newSetupTestFixture(t)
	const key = "aaaaaaaaaaaaaaaa"
	if _, err := workspace.DefaultStore(f.env).AddRepoLocked(setupDefaultWorkspace, workspace.Repo{RepoKey: key, Name: "the-api", LocalPathHint: f.repoDir}); err != nil {
		t.Fatalf("first add: %v", err)
	}
	if _, err := registerRepoInWorkspace(context.Background(), nil, f.opts, setupDefaultWorkspace, f.repoDir, key); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	manifest, err := workspace.DefaultStore(f.env).LoadManifest(setupDefaultWorkspace)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if len(manifest.Repos) != 1 || manifest.Repos[0].Name != "the-api" {
		t.Fatalf("re-running setup erased the member's name: %+v", manifest.Repos)
	}
}

// TestCorruptWorkspaceManifestNamesTheFileToFix: an unreadable manifest blocks
// registration for every repo in the workspace, permanently, and the raw JSON
// error named neither the file nor a way out.
func TestCorruptWorkspaceManifestNamesTheFileToFix(t *testing.T) {
	f := newSetupTestFixture(t)
	dir, err := workspace.DefaultStore(f.env).Dir(setupDefaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, workspace.ManifestName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, addErr := workspace.DefaultStore(f.env).AddRepoLocked(setupDefaultWorkspace, workspace.Repo{RepoKey: "bbbbbbbbbbbbbbbb", LocalPathHint: f.repoDir})
	if addErr == nil {
		t.Fatal("a corrupt manifest must not be silently replaced: the other members would be dropped")
	}
	if !strings.Contains(addErr.Error(), workspace.ManifestName) {
		t.Fatalf("the error must name the file that wedged the workspace, got %v", addErr)
	}
}
