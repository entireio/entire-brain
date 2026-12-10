package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/entireio/entire-brain/internal/cli/internal/cmdutil"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
	"github.com/entireio/entire-brain/internal/cli/internal/parentwatch"
	"github.com/spf13/cobra"
)

// memory_cmd.go is the administration surface over the durable work
// record: content-free lifecycle hints (`memory notify`, the endpoint
// implemented host adapters call across the external Entire CLI boundary),
// reconciliation against the canonical manifest, a bounded synchronous
// worker, and inspect/retry/cancel verbs. Reconciliation remains the
// correctness authority: losing every hint and job file loses no memory.

// resolveSessionsBrain resolves the current repository's brain storage for the
// memory administration commands.
func resolveSessionsBrain(ctx context.Context, opts Options) (repoStorage, error) {
	target := agentSurfaceTarget(opts, nil)
	repoDir, local, err := base.ResolveLocalTargetRepoDir(ctx, opts.Runner, target)
	if err != nil {
		return repoStorage{}, err
	}
	if !local {
		return repoStorage{}, fmt.Errorf("sessions administration requires a local repository path: %s", target)
	}
	return repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir)
}

func newMemoryCommand(opts Options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Manage conversation indexing and background jobs",
		Long:  "Inspect and drive the durable conversation-projection work record (hints, jobs, receipts)",
	}
	cmd.AddCommand(newMemoryNotifyCommand(opts))
	cmd.AddCommand(newMemoryPushWorkCommand(opts))
	cmd.AddCommand(newMemoryStatusCommand(opts))
	cmd.AddCommand(newMemoryReconcileCommand(opts))
	cmd.AddCommand(newMemoryJobsCommand(opts))
	cmd.AddCommand(newMemoryRetryCommand(opts))
	cmd.AddCommand(newMemoryCancelCommand(opts))
	cmd.AddCommand(newMemoryWorkerCommand(opts))
	cmd.AddCommand(newMemoryRepairCommand(opts))
	cmd.AddCommand(newMemoryRebuildCommand(opts))
	cmd.AddCommand(newMemoryMigrateCommand(opts))
	return cmd
}

// memoryWorkerMaxLeaseSleep bounds how long a scheduled worker may hold the
// per-Brain coordinator while it is only WAITING. Taking the lease before the
// sleep is what keeps repeated notifications from piling up detached sleepers,
// but holding it for the WHOLE wait froze the Brain: nextMemoryWorkerDelay
// returns the time until the earliest pending job, a backed-off retry puts that
// nearly two hours out, and for that whole window every watch tick, session hook
// and nudge got `already_active` and did nothing. A long wait is now served
// WITHOUT the lease and only its last minute with it, so one backed-off job can
// no longer block unrelated work.
//
// It is a variable only so tests can exercise the boundary without sleeping for
// production time.
var memoryWorkerMaxLeaseSleep = time.Minute

const (
	// A failed prepass reschedules itself. These bound that chain. Without a
	// bound it ran at a fixed one-minute interval forever: a permanently broken
	// delta export (a repository where `entire` is disabled, say) produced 1285
	// consecutive failures across 21.6 unbroken hours on one real machine.
	memoryWorkerPrepassRetryBase     = time.Minute
	memoryWorkerPrepassRetryCeiling  = 30 * time.Minute
	memoryWorkerPrepassRetryAttempts = 8

	// memoryWorkerOutcomeDegraded is the coordinator outcome for a pass that
	// completed its projection work but could not export new sessions. It is
	// neither "complete" (the pass did not do what it was launched to do) nor
	// "failed" (the projection lanes ran). Before it existed a failed prepass
	// left last_outcome="complete", so the health surfaces reported success
	// while the failures accumulated.
	memoryWorkerOutcomeDegraded = "degraded"
)

// memoryWorkerPrepassRetry returns the delay before the next attempt in a
// prepass-failure relaunch chain, and whether the chain continues at all.
// failures counts the consecutive failures INCLUDING the one just observed, so
// the schedule is 1m, 2m, 4m, 8m, 16m, 30m, 30m and then give up — about two
// hours of retries rather than a day and a half. A chain gives up silently only
// in the sense that it stops relaunching: the degraded outcome and the worker
// log both record why, and any new lifecycle event starts a fresh chain,
// because an external event is new evidence that the condition may have changed.
func memoryWorkerPrepassRetry(failures int) (time.Duration, bool) {
	if failures < 1 || failures >= memoryWorkerPrepassRetryAttempts {
		return 0, false
	}
	delay := memoryWorkerPrepassRetryBase
	for i := 1; i < failures; i++ {
		delay *= 2
		if delay >= memoryWorkerPrepassRetryCeiling {
			return memoryWorkerPrepassRetryCeiling, true
		}
	}
	return delay, true
}

// memoryWorkerLaunch is the best-effort, non-blocking worker launch used by
// notify. Injectable for tests; a launch failure never fails the host.
var memoryWorkerLaunch = func(repoDir string) error {
	return memoryWorkerLaunchAfter(repoDir, 0, 0)
}

var memoryWorkerLaunchAfter = func(repoDir string, delay time.Duration, prepassFailures int) error {
	args := []string{"memory", "worker", "--once"}
	if delay > 0 {
		args = append(args, "--delay", delay.String())
	}
	if prepassFailures > 0 {
		args = append(args, "--prepass-failures", strconv.Itoa(prepassFailures))
	}
	return launchDetachedSelf(repoDir, args...)
}

// underGoTest reports whether this process is a `go test` binary.
//
// It asks two independent questions because either can be wrong on its own: the
// binary name is absent when a harness renames or copies the executable, and
// the flag is absent in a `go test -c` binary run directly. Both are cheap and
// a false positive only costs a skipped background worker.
func underGoTest() bool {
	if exe, err := os.Executable(); err == nil && isGoTestBinaryName(exe) {
		return true
	}
	// The testing package registers test.* on the default FlagSet during init.
	// Production builds never import it, so this is nil there. Checked through
	// flag rather than testing.Testing() precisely so the testing package stays
	// out of the shipped binary, where it would register its flags for real.
	return flag.Lookup("test.v") != nil
}

// isGoTestBinaryName reports whether exe is named the way `go test` names the
// binary it builds: <package>.test, or <package>.test.exe on Windows.
func isGoTestBinaryName(exe string) bool {
	name := strings.ToLower(filepath.Base(exe))
	name = strings.TrimSuffix(name, ".exe")
	return strings.HasSuffix(name, ".test")
}

// launchDetachedSelf re-execs this plugin binary detached with the
// worker-origin environment, the one spawn shape every detached verb shares.
//
// It REFUSES to run under `go test`, and that refusal is load bearing rather
// than tidiness. os.Executable() there is the package's own test binary, which
// does not understand "memory worker --once": it treats them as positional
// arguments and re-runs THE WHOLE PACKAGE, which reaches this function again.
// On a Windows machine where the enclosing directory happened to be a git
// repository, that built a chain of 34 test binaries, each the child of the
// last, one more every 15-75 seconds. The chain outlived the run, timed the
// package out at ten minutes (it passes in 376s without it), held the test
// binary open against deletion, and -- because every link re-ran the full
// suite in the wrong repository -- wrote agent setup files into the user's
// home directory.
//
// Tests that need the launch observed inject memoryWorkerLaunch or
// memoryWorkerLaunchAfter. This path is the one nothing injects, so it fails
// closed. Callers already treat a launch error as best effort.
func launchDetachedSelf(repoDir string, args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if underGoTest() {
		return fmt.Errorf("refusing to re-exec %s under go test: a test binary "+
			"re-runs its package instead of running %q, which recurses", filepath.Base(exe), strings.Join(args, " "))
	}
	command := exec.Command(exe, args...)
	command.Dir = repoDir
	command.Env = memoryWorkerChildEnvironment(os.Environ(), repoDir)
	command.Stdout = nil
	command.Stderr = nil
	if err := command.Start(); err != nil {
		return err
	}
	// Reap the child instead of releasing the handle. Process.Release() drops
	// the Go-side handle but the process stays this process's child at the OS
	// level, and the Go runtime installs no SIGCHLD reaper, so every launch
	// left a <defunct> entry for the parent's whole lifetime. A long-lived
	// `entire brain watch` launches one worker per tick with changes
	// and accumulated a PID each time, up to RLIMIT_NPROC. Waiting in a
	// goroutine keeps the launch non-blocking and does not tie the child's
	// lifetime to ours: if this process exits first, the child is reparented
	// and keeps running exactly as before.
	go func() { _ = command.Wait() }()
	return nil
}

// memoryWorkerChildEnvironment replaces inherited routing values instead of
// appending duplicates. Workspace/watch processes can be bound to repo A while
// launching a worker for repo B; the child must resolve only B's Brain and work
// queue. Windows environment keys are case-insensitive.
func memoryWorkerChildEnvironment(environ []string, repoDir string) []string {
	replacements := []struct{ key, value string }{
		{key: base.EnvRepoRoot, value: repoDir},
		{key: memoryWorkerOriginEnv, value: "1"},
		// launchDetachedSelf children outlive their spawner by design; without
		// this marker the parent-death watchdog kills the worker when the
		// short-lived notify process exits.
		{key: parentwatch.DetachedEnv, value: "1"},
	}
	out := make([]string, 0, len(environ)+len(replacements))
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		replaced := false
		for _, replacement := range replacements {
			if key == replacement.key || (runtime.GOOS == "windows" && strings.EqualFold(key, replacement.key)) {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, entry)
		}
	}
	for _, replacement := range replacements {
		out = append(out, replacement.key+"="+replacement.value)
	}
	return out
}

var memoryWorkerPrepass = func(ctx context.Context, opts Options, repoDir string) error {
	perRepo := opts
	perRepo.Env.RepoRoot = repoDir
	cmd := &cobra.Command{Use: "memory-worker-prepass"}
	cmd.SetContext(ctx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	// Background worker: never run the destructive transcript cache sweep.
	// Nobody reads this process's stderr, so a deleted-files notice here would
	// be silent anyway, and the sweep is user-invoked export's job.
	_, err := runRefreshDeltaStats(cmd, perRepo, true, true)
	return err
}

// recordMemoryLifecycleAndLaunch is the host/startup/watch integration seam.
// It durably records the content-free event before best-effort launch, so a
// launch failure can never lose work or fail the host lifecycle operation.
func recordMemoryLifecycleAndLaunch(brainDir, repoDir, repoKey, sessionID, branch, event string, now time.Time) (memoryLifecycleHint, string, error) {
	var hint memoryLifecycleHint
	err := brainstore.WithBrainWriteLock(brainDir, func() error {
		var writeErr error
		hint, writeErr = writeMemoryHint(brainDir, repoKey, sessionID, strings.TrimSpace(branch), event, now)
		return writeErr
	})
	if err != nil {
		return memoryLifecycleHint{}, "", err
	}
	if err := memoryWorkerLaunch(repoDir); err != nil {
		return hint, "worker launch failed (reconciliation will repair): " + err.Error(), nil
	}
	return hint, "", nil
}

func reconcileMemoryAndLaunch(ctx context.Context, opts Options, repoDir, trigger string, launch bool) (int, string, error) {
	perRepo := opts
	perRepo.Env.RepoRoot = repoDir
	storage, err := resolveSessionsBrain(ctx, perRepo)
	if err != nil {
		return 0, "", err
	}
	created := 0
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	created, err = reconcileMemoryJobs(ctx, storage.BrainDir, trigger, now().UTC())
	if err != nil {
		return created, "", err
	}
	// launch=false (`setup --no-daemon`) and a paused brain keep the durable
	// queue but spawn no worker that can outlive the invocation; the next
	// notify or watch tick serves the queue.
	if !launch || base.BackgroundPaused(perRepo.Env) {
		return created, "", nil
	}
	if err := memoryWorkerLaunch(repoDir); err != nil {
		return created, "worker launch failed (reconciliation will repair): " + err.Error(), nil
	}
	return created, "", nil
}

func newMemoryNotifyCommand(opts Options) *cobra.Command {
	var event, session, branch, repoKey, pushed, remote string
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "notify",
		Short: "Record a host event (session_start | checkpoint | push) and start background work",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if memoryWorkerOrigin() {
				if jsonOut {
					return cmdutil.WriteJSON(cmd, map[string]any{"ignored": true, "reason": "worker_origin"})
				}
				fmt.Fprintln(cmd.OutOrStdout(), "ignored memory notification from worker origin")
				return nil
			}
			// Keep the legacy event accepted, but do not enqueue or run work.
			if event == "session_end" {
				if jsonOut {
					return cmdutil.WriteJSON(cmd, map[string]any{"ignored": true, "reason": "session_end_removed"})
				}
				return nil
			}
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			repoDir, local, err := base.ResolveLocalTargetRepoDir(cmd.Context(), opts.Runner, agentSurfaceTarget(opts, nil))
			if err != nil {
				return err
			}
			if !local {
				return fmt.Errorf("memory worker requires a local repository")
			}
			// Brain resolution is the repository-identity authority. A host may
			// omit the redundant key; when it supplies one, retain strict equality
			// validation so the value can never select or redirect storage.
			suppliedRepoKey := strings.TrimSpace(repoKey)
			if suppliedRepoKey != "" && suppliedRepoKey != storage.Key {
				return fmt.Errorf("repo-key %q does not match the resolved repository %q", repoKey, storage.Key)
			}
			// A push hint means the platform is about to learn this branch's
			// commits: dispatch the fact-store upload in a detached child and
			// return. A push carries no single session, so there is no
			// per-session lifecycle record to write and no worker to nudge.
			// Best-effort; a later sync event retries pending records.
			if event == "push" {
				if err := memoryPushWorkLaunch(repoDir, strings.TrimSpace(branch), strings.TrimSpace(pushed), strings.TrimSpace(remote)); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "push work launch failed (pending until the next sync): %v\n", err)
				}
				if jsonOut {
					return cmdutil.WriteJSON(cmd, map[string]any{"dispatched": "push"})
				}
				fmt.Fprintln(cmd.OutOrStdout(), "dispatched push upload")
				return nil
			}
			if event == "checkpoint" {
				// A checkpoint carries no pre-push ref list; anchors must
				// already be remote-tracked to upload.
				if err := memoryPushWorkLaunch(repoDir, strings.TrimSpace(branch), "", ""); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "checkpoint upload launch failed (pending until the next sync): %v\n", err)
				}
			}
			hint, warning, err := recordMemoryLifecycleAndLaunch(storage.BrainDir, repoDir, storage.Key, session, branch, event, opts.Now().UTC())
			if err != nil {
				return err
			}

			if jsonOut {
				payload := map[string]any{"recorded": hint.LastEvent, "session_id": hint.SessionID, "generation": hint.Generation}
				if warning != "" {
					payload["warning"] = warning
				}
				return cmdutil.WriteJSON(cmd, payload)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "recorded %s hint for session %s (generation %d)\n", hint.LastEvent, hint.SessionID, hint.Generation)
			if warning != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), warning)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&event, "event", "", "Lifecycle event: session_start | checkpoint | push")
	cmd.Flags().StringVar(&session, "session", "", "Canonical session id (required for session/checkpoint events)")
	cmd.Flags().StringVar(&branch, "branch", "", "Captured branch when the host knows it")
	cmd.Flags().StringVar(&repoKey, "repo-key", "", "Optional canonical repository key; when supplied, must match the resolved repository")
	cmd.Flags().StringVar(&pushed, "pushed", "", "Comma-separated local SHAs from the pre-push ref list (push event only)")
	cmd.Flags().StringVar(&remote, "remote", "", "URL of the remote the push targets (push event only)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}

// reconcileMemoryJobsLocked compares the canonical manifest with the current
// projection receipts and enqueues a pending job for every session whose
// input digest is not yet represented. Existing jobs of the same identity are
// never recreated (an invalid job stays visible for repair); a newer digest
// supersedes older non-excluded jobs for the same session scope. Caller
// holds the brain write lock.
type memoryTranscriptDigest struct {
	digest string
	err    error
}

// memoryProjectionCommit identifies the active receipt file and its committed
// bytes. The empty history also has a known identity, distinct from a legacy
// running row that never recorded a commitment.
func memoryProjectionCommit(source *historySourceManifest) string {
	path, digest := "", ""
	if source != nil {
		path, digest = source.ProjectionStatePath, source.ProjectionStateDigest
	}
	hash := sha256.Sum256([]byte(path + "\x00" + digest))
	return "sha256:" + hex.EncodeToString(hash[:])
}

// New cancellations record the immutable publication under the same lock
// as the manifest commit. A matching receipt prepared before cancellation
// can thus count when it commits afterward. Reactivating the acknowledgement
// or preclaim receipt cannot release the hold.
func receiptFollowsCancellation(job memoryJob, cancelledAt, publishedAt time.Time, currentCommit string) bool {
	if job.ClaimProjection != "" && (!brainstore.ValidSHA256Identity(job.ClaimProjection) || job.ClaimProjection == currentCommit) {
		return false
	}
	if job.CancelProjection != nil {
		return brainstore.ValidSHA256Identity(*job.CancelProjection) && *job.CancelProjection != currentCommit
	}
	// A claim witness alone cannot order publication against a later request.
	// Legacy rows lack an acknowledgement identity. Use proof strictly later than
	// both durable times, even if the worker sampled its clock before the
	// cancellation acquired the write lock.
	return job.FinishedAt != nil && !job.FinishedAt.IsZero() && !cancelledAt.IsZero() &&
		publishedAt.After(*job.FinishedAt) && publishedAt.After(cancelledAt)
}

// Repeated cancellation of a legacy superseded claim races an independent
// history publisher. Use the same authenticated receipt and ordering rule
// as reconciliation before erasing the outstanding request.
func supersededCancellationOutcome(dir string, job memoryJob, request *memoryCancellationRequest) (string, error) {
	manifest, err := bmanifest.Load(dir)
	if err != nil {
		return "", err
	}
	source := existingHistorySource(manifest)
	proofs, state, err := loadProjectionStateChecked(dir, source)
	if state == projectionStateUnsafe || state == projectionStateUnsupported {
		return "", err
	}
	proof, ok := proofs.receiptFor(job.SessionRef)
	if ok && proof.InputDigest == job.InputDigest &&
		receiptFollowsCancellation(job, request.RequestedAt, proof.CompletedAt, memoryProjectionCommit(source)) {
		return memoryJobStateComplete, nil
	}
	return memoryJobStateCancelled, nil
}

type memoryReconcileSnapshot struct {
	manifestIdentity string
	projectionCommit string
	digests          map[string]memoryTranscriptDigest
	unreadable       map[string]bool // fallback digests for paths still present but unreadable
}

func unreadableMemoryInputDigest(repoKey, branch, id, rel string) string {
	sum := sha256.Sum256([]byte(repoKey + "\x00" + branch + "\x00" + id + "\x00" + rel))
	return "sha256:" + hex.EncodeToString(sum[:])
}

var memoryReconcileTranscriptDigest = sessionTranscriptDigest

func memoryManifestIdentity(manifest *exportManifest) (string, error) {
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func prepareMemoryReconcileSnapshot(ctx context.Context, brainDir string) (*memoryReconcileSnapshot, error) {
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		return nil, err
	}
	identity, err := memoryManifestIdentity(manifest)
	if err != nil {
		return nil, err
	}
	snapshot := &memoryReconcileSnapshot{
		manifestIdentity: identity,
		projectionCommit: memoryProjectionCommit(existingHistorySource(manifest)),
		digests:          map[string]memoryTranscriptDigest{},
		unreadable:       map[string]bool{},
	}
	if manifest.Sources == nil || manifest.Sources.Sessions == nil {
		return snapshot, nil
	}
	for _, session := range manifest.Sources.Sessions.Sessions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel := filepath.ToSlash(strings.TrimSpace(session.TranscriptPath))
		if rel == "" {
			continue
		}
		entry, exists := snapshot.digests[rel]
		if !exists {
			entry.digest, entry.err = memoryReconcileTranscriptDigest(brainDir, rel)
			snapshot.digests[rel] = entry
		}
		if id := strings.TrimSpace(session.SessionID); entry.err != nil && id != "" {
			branch := strings.TrimSpace(session.Branch)
			if branch == "" {
				branch = strings.TrimSpace(manifest.Sources.Sessions.DefaultBranch)
			}
			snapshot.unreadable[unreadableMemoryInputDigest(manifest.RepoKey, branch, id, rel)] = true
		}
	}
	return snapshot, nil
}

func reconcileMemoryJobs(ctx context.Context, brainDir, trigger string, now time.Time) (int, error) {
	return reconcileMemoryJobsForAdmin(ctx, brainDir, trigger, now, false, nil)
}

// reconcileMemoryJobsForAdmin shares the correctness path used by the worker
// while optionally collecting a content-free operation receipt. Dry-run calls
// the same decision logic but never acquires the filesystem write lock and
// never invokes a state writer, so even its coordination footprint is read-only.
func reconcileMemoryJobsForAdmin(ctx context.Context, brainDir, trigger string, now time.Time, dryRun bool, receipt *memoryOperationReceipt) (int, error) {
	for attempt := 0; attempt < 2; attempt++ {
		snapshot, err := prepareMemoryReconcileSnapshot(ctx, brainDir)
		if err != nil {
			return 0, err
		}
		created := 0
		apply := func() error {
			var applyErr error
			created, applyErr = reconcileMemoryJobsLockedDetailed(brainDir, trigger, now, snapshot, dryRun, receipt)
			return applyErr
		}
		if dryRun {
			err = apply()
		} else {
			err = brainstore.WithBrainWriteLockContext(ctx, brainDir, apply)
		}
		if err == nil || !strings.Contains(err.Error(), brainstore.SourceStaleCode) {
			return created, err
		}
	}
	return 0, fmt.Errorf("%s: manifest changed during reconciliation", brainstore.SourceStaleCode)
}

func reconcileMemoryJobsLocked(brainDir, trigger string, now time.Time, snapshot *memoryReconcileSnapshot) (created int, err error) {
	return reconcileMemoryJobsLockedDetailed(brainDir, trigger, now, snapshot, false, nil)
}

func reconcileMemoryJobsLockedDetailed(brainDir, trigger string, now time.Time, snapshot *memoryReconcileSnapshot, dryRun bool, receipt *memoryOperationReceipt) (created int, err error) {
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		return 0, err
	}
	identity, err := memoryManifestIdentity(manifest)
	if err != nil {
		return 0, err
	}
	if snapshot == nil || identity != snapshot.manifestIdentity {
		return 0, fmt.Errorf("%s: manifest changed during reconciliation", brainstore.SourceStaleCode)
	}
	var source *historySourceManifest
	if manifest.Sources != nil {
		source = manifest.Sources.History
	}
	receipts, receiptState, receiptErr := loadProjectionStateChecked(brainDir, source)
	if receiptState == projectionStateUnsupported || receiptState == projectionStateUnsafe {
		return 0, receiptErr
	}
	inventory := loadMemoryJobInventory(brainDir)
	if err := memoryJobEnumerationError(inventory.Issues); err != nil {
		return 0, err
	}
	jobs := inventory.Jobs
	byID := map[string]memoryJob{}
	for _, job := range jobs {
		byID[job.JobID] = job
	}
	recordTransition := func(job memoryJob, state, errorCode string) (memoryJob, error) {
		artifactIndex := -1
		if receipt != nil {
			artifactIndex = len(receipt.Artifacts)
			newState := state
			if !dryRun {
				newState = "write_outcome_unknown"
			}
			receipt.JobIDs = append(receipt.JobIDs, job.JobID)
			receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
				Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: newState,
			})
		}
		if dryRun {
			job.State = state
			return job, nil
		}
		updated, transitionErr := transitionMemoryJob(brainDir, job, state, now, errorCode)
		if transitionErr == nil && artifactIndex >= 0 {
			receipt.Artifacts[artifactIndex].NewState = state
		}
		return updated, transitionErr
	}
	recordCreate := func(job memoryJob) error {
		artifactIndex := -1
		if receipt != nil {
			artifactIndex = len(receipt.Artifacts)
			newState := job.State
			if !dryRun {
				newState = "write_outcome_unknown"
			}
			receipt.JobIDs = append(receipt.JobIDs, job.JobID)
			receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
				Path: memoryJobRel(job.JobID), PriorState: "absent", NewState: newState,
			})
		}
		if dryRun {
			return nil
		}
		writeErr := saveMemoryJob(brainDir, job)
		if writeErr == nil && artifactIndex >= 0 {
			receipt.Artifacts[artifactIndex].NewState = job.State
		}
		return writeErr
	}
	recordSettlement := func(job memoryJob, state string, cancellation *memoryCancellationRequest) (memoryJob, error) {
		artifactIndex := -1
		cancellationArtifactIndex := -1
		if receipt != nil {
			artifactIndex = len(receipt.Artifacts)
			newState := state
			if !dryRun {
				newState = "write_outcome_unknown"
			}
			receipt.JobIDs = append(receipt.JobIDs, job.JobID)
			receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
				Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: newState,
			})
			if cancellation != nil {
				cancellationArtifactIndex = len(receipt.Artifacts)
				cancellationState := "absent"
				if !dryRun {
					cancellationState = "write_outcome_unknown"
				}
				receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
					Path: memoryCancellationRel(job.JobID), PriorState: "requested", NewState: cancellationState,
				})
			}
		}
		if dryRun {
			job.State = state
			return job, nil
		}
		updated, settleErr := settleUnclaimedMemoryJob(brainDir, job, state, now, cancellation)
		if settleErr == nil && artifactIndex >= 0 {
			receipt.Artifacts[artifactIndex].NewState = state
			if cancellationArtifactIndex >= 0 {
				receipt.Artifacts[cancellationArtifactIndex].NewState = "absent"
			}
		}
		return updated, settleErr
	}
	// Index jobs by session so even an idle pass examines only that session's
	// history. An active owner settles its own claim at the publication boundary.
	scopeJobIDs := map[string][]string{}
	for _, job := range jobs {
		if job.Kind == memoryJobKindProjection {
			scopeJobIDs[job.SessionRef] = append(scopeJobIDs[job.SessionRef], job.JobID)
		}
	}
	indexCreated := func(job memoryJob) {
		byID[job.JobID] = job
		scopeJobIDs[job.SessionRef] = append(scopeJobIDs[job.SessionRef], job.JobID)
	}
	retireObsolete := func(ref, digest string, keepComplete bool) error {
		for _, scopedID := range scopeJobIDs[ref] {
			job := byID[scopedID]
			if job.InputDigest == digest {
				continue
			}
			if snapshot.unreadable[job.InputDigest] {
				// Keep the diagnostic visible. An operator may have retried
				// this fallback, but only the readable sibling can earn a receipt.
				if job.State == memoryJobStatePending || job.State == memoryJobStateRetryable {
					updated, err := recordTransition(job, memoryJobStateInvalid, "memory_source_unreadable")
					if err != nil {
						return err
					}
					byID[updated.JobID] = updated
				}
				continue
			}
			switch job.State {
			case memoryJobStatePending, memoryJobStateRetryable, memoryJobStateInvalid:
			case memoryJobStateComplete:
				if keepComplete {
					continue
				}
			default:
				continue
			}
			updated, terr := recordTransition(job, memoryJobStateSuperseded, "")
			if terr != nil {
				return terr
			}
			byID[updated.JobID] = updated
		}
		return nil
	}
	if manifest.Sources == nil || manifest.Sources.Sessions == nil {
		return 0, nil
	}
	seenRefs := map[string]bool{}
	for _, session := range manifest.Sources.Sessions.Sessions {
		id := strings.TrimSpace(session.SessionID)
		if id == "" {
			// Mirror buildProjectionReceiptsFromSnapshot, which skips sessions
			// with no canonical receipt identity. Enqueueing one here created a
			// job the receipt builder can never satisfy: the worker rebuilt and
			// republished the whole history projection, found no receipt, and
			// settled retryable_error, once per attempt, before parking the job
			// permanently and leaving `memory status` degraded forever.
			continue
		}
		rel := filepath.ToSlash(strings.TrimSpace(session.TranscriptPath))
		if rel == "" {
			continue
		}
		branch := strings.TrimSpace(session.Branch)
		if branch == "" {
			branch = strings.TrimSpace(manifest.Sources.Sessions.DefaultBranch)
		}
		preparedDigest, ok := snapshot.digests[rel]
		if !ok {
			return created, fmt.Errorf("%s: transcript set changed during reconciliation", brainstore.SourceStaleCode)
		}
		digest, digestErr := preparedDigest.digest, preparedDigest.err
		if digestErr != nil {
			digest = unreadableMemoryInputDigest(manifest.RepoKey, branch, id, rel)
			ref, _ := conversationSessionRef(manifest.RepoKey, branch, id, digest)
			jobID := memoryJobID(manifest.RepoKey, ref, digest, memoryJobKindProjection)
			if _, blocked := inventory.issueForJobID(jobID); blocked {
				continue
			}
			if existing, exists := byID[jobID]; exists {
				// The fallback ID identifies this exact scope and unreadable
				// path, including jobs written before origin was recorded.
				if existing.State == memoryJobStateSuperseded {
					updated, terr := recordTransition(existing, memoryJobStateInvalid, "memory_source_unreadable")
					if terr != nil {
						return created, terr
					}
					byID[jobID] = updated
				}
				continue
			}
			finished := now
			job := memoryJob{
				SchemaVersion: memoryJobSchemaVersion, JobID: jobID, Kind: memoryJobKindProjection,
				RepoKey: manifest.RepoKey, SessionID: id, SessionRef: ref, Branch: branch,
				InputDigest: digest, Trigger: trigger, State: memoryJobStateInvalid,
				CreatedAt: now, AvailableAt: now, FinishedAt: &finished,
				Error: newMemoryJobError("memory_source_unreadable"),
			}
			if err := recordCreate(job); err != nil {
				return created, err
			}
			indexCreated(job)
			created++
			continue
		}
		ref, _ := conversationSessionRef(manifest.RepoKey, branch, id, digest)
		// The receipt builder keeps the first digest per session ref; later
		// duplicates must not reopen what the first entry just retired.
		if seenRefs[ref] {
			continue
		}
		seenRefs[ref] = true
		jobID := memoryJobID(manifest.RepoKey, ref, digest, memoryJobKindProjection)
		if receipt, ok := receipts.receiptFor(ref); ok && receipt.InputDigest == digest {
			held := false
			if existing, exists := byID[jobID]; exists {
				switch existing.State {
				case memoryJobStateExcluded:
					held = true
				case memoryJobStateComplete, memoryJobStateRunning:
					// Preserve completed work and the active owner's claim.
				default:
					request, _ := loadMemoryCancellationRequest(brainDir, existing.JobID)
					state := memoryJobStateComplete
					if existing.State == memoryJobStateCancelled {
						cancelledAt := existing.CancelRequestedAt
						if cancelledAt == nil {
							cancelledAt = existing.FinishedAt
						}
						if cancelledAt == nil || !receiptFollowsCancellation(existing, *cancelledAt, receipt.CompletedAt, snapshot.projectionCommit) {
							held = true
							break
						}
					}
					if existing.State == memoryJobStateSuperseded && request != nil &&
						!receiptFollowsCancellation(existing, request.RequestedAt, receipt.CompletedAt, snapshot.projectionCommit) {
						state, held = memoryJobStateCancelled, true
					}
					updated, err := recordSettlement(existing, state, request)
					if err != nil {
						return created, err
					}
					byID[jobID] = updated
				}
			}
			// A queued alternate is obsolete. An operator hold also keeps
			// finished neighbours, and a live claim keeps its owner.
			if err := retireObsolete(ref, digest, held); err != nil {
				return created, err
			}
			continue // current: receipts, not jobs, are the proof
		}
		if _, blocked := inventory.issueForJobID(jobID); blocked {
			continue
		}
		if existing, exists := byID[jobID]; exists {
			// A completed job is history, not proof. If its receipt is missing
			// or stale, reactivate the same identity immediately so loss of a
			// disposable receipt cannot suppress repair until pruning.
			// A superseded job whose digest has returned is the same case:
			// the canonical input is this identity again but nothing proves it.
			// Restoring a superseded job must not bypass the automatic retry
			// bound or a retry delay it carried when it was superseded.
			// A row superseded before the origin was recorded cannot show whether
			// its last attempt finished, so at the attempt limit it is parked.
			// A pending job already had an authorized claim. Superseding it
			// before the claim runs cannot spend that authorization.
			if existing.State == memoryJobStateSuperseded {
				request, markerErr := loadMemoryCancellationRequest(brainDir, existing.JobID)
				if request != nil || markerErr != nil {
					var updated memoryJob
					var err error
					if request != nil {
						updated, err = recordSettlement(existing, memoryJobStateCancelled, request)
					} else {
						updated, err = recordTransition(existing, memoryJobStateInvalid, unreadableMemoryCancellation)
					}
					if err != nil {
						return created, err
					}
					byID[jobID] = updated
					if err := retireObsolete(ref, digest, true); err != nil {
						return created, err
					}
					continue
				}
			}
			eligibleBeforeSupersession := existing.SupersededFrom == memoryJobStateComplete || existing.SupersededFrom == memoryJobStatePending
			restoreBackoff := existing.State == memoryJobStateSuperseded && (existing.Error != nil || (!eligibleBeforeSupersession && existing.AvailableAt.After(now)))
			restoreDeferred := (existing.State == memoryJobStateComplete || existing.State == memoryJobStateSuperseded) && existing.deferredRetry()
			if restoreBackoff || restoreDeferred {
				// Older rows may carry just the prior retry deadline. Restoring
				// retryable state preserves backoff and lets an explicit retry
				// release it, including a park at the automatic attempt limit.
				updated, terr := recordTransition(existing, memoryJobStateRetryable, "")
				if terr != nil {
					return created, terr
				}
				byID[jobID] = updated
			} else if existing.State == memoryJobStateComplete || existing.State == memoryJobStateSuperseded {
				// A successful owner's claim consumed its queue time. An unclaimed
				// pending authorization still carries its original availability.
				consumed := existing.StartedAt != nil && (existing.State == memoryJobStateComplete || existing.SupersededFrom == memoryJobStateComplete)
				if consumed || !existing.AvailableAt.After(now) {
					existing.AvailableAt = now
				}
				updated, terr := recordTransition(existing, memoryJobStatePending, "")
				if terr != nil {
					return created, terr
				}
				byID[jobID] = updated
			}
			// Whatever state the canonical job is in, unowned obsolete jobs
			// must not survive to run again after a live claim settles.
			// An operator hold (excluded or cancelled) keeps finished neighbours.
			held := existing.State == memoryJobStateExcluded || existing.State == memoryJobStateCancelled
			if err := retireObsolete(ref, digest, held); err != nil {
				return created, err
			}
			continue
		}
		// A new digest supersedes every older non-excluded, unowned job for the
		// scope. A running claim keeps its owner and settles itself.
		if err := retireObsolete(ref, digest, false); err != nil {
			return created, err
		}
		job := memoryJob{
			SchemaVersion: memoryJobSchemaVersion, JobID: jobID, Kind: memoryJobKindProjection,
			RepoKey: manifest.RepoKey, SessionID: id, SessionRef: ref, Branch: branch,
			InputDigest: digest, Trigger: trigger, State: memoryJobStatePending,
			CreatedAt: now, AvailableAt: now,
		}
		if err := recordCreate(job); err != nil {
			return created, err
		}
		indexCreated(job)
		created++
	}
	return created, nil
}

type memoryWorkerStats struct {
	JobsCreated   int  `json:"jobs_created"`
	JobsCompleted int  `json:"jobs_completed"`
	JobsRetried   int  `json:"jobs_retried"`
	JobsRecovered int  `json:"jobs_recovered"`
	JobsCancelled int  `json:"jobs_cancelled"`
	JobsPruned    int  `json:"jobs_pruned"`
	HintsConsumed int  `json:"hints_consumed"`
	AlreadyActive bool `json:"already_active,omitempty"`
	Paused        bool `json:"paused,omitempty"`
	PrepassFailed bool `json:"prepass_failed,omitempty"`
	// PrepassError is why the pass failed. The bool alone told a reader that
	// something was wrong without telling them what, which is the state the
	// 1285-failure incident was invisible in.
	PrepassError string `json:"prepass_error,omitempty"`
	// PrepassGaveUp reports that the relaunch chain this failure belongs to has
	// exhausted memoryWorkerPrepassRetryAttempts and will not reschedule
	// itself. The condition is durable, so the honest answer is to stop rather
	// than keep a failing pass running once a minute for a day.
	PrepassGaveUp  bool     `json:"prepass_gave_up,omitempty"`
	HealthDegraded bool     `json:"health_degraded,omitempty"`
	HealthIssues   []string `json:"health_issues,omitempty"`
}

func memoryHintConsumable(hint memoryLifecycleHint, scopes int, satisfied bool) bool {
	return scopes > 0 && satisfied && (hint.Branch != "" || scopes == 1)
}

func maintainMemoryWorkerStateLocked(brainDir string, now time.Time, snapshot *memoryReconcileSnapshot) (memoryWorkerStats, error) {
	var stats memoryWorkerStats
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		return stats, err
	}
	identity, err := memoryManifestIdentity(manifest)
	if err != nil {
		return stats, err
	}
	if snapshot == nil || identity != snapshot.manifestIdentity {
		return stats, fmt.Errorf("%s: manifest changed during maintenance", brainstore.SourceStaleCode)
	}
	var source *historySourceManifest
	if manifest.Sources != nil {
		source = manifest.Sources.History
	}
	receipts, receiptState, receiptErr := loadProjectionStateChecked(brainDir, source)
	if receiptState == projectionStateUnsupported || receiptState == projectionStateUnsafe {
		return stats, receiptErr
	}
	hints, issues := loadMemoryHintsChecked(brainDir)
	if err := memoryStateError(issues); err != nil {
		return stats, err
	}
	for _, hint := range hints {
		scopes, satisfied := 0, true
		if manifest.Sources != nil && manifest.Sources.Sessions != nil {
			for _, session := range manifest.Sources.Sessions.Sessions {
				if strings.TrimSpace(session.SessionID) != hint.SessionID {
					continue
				}
				branch := strings.TrimSpace(session.Branch)
				if branch == "" {
					branch = strings.TrimSpace(manifest.Sources.Sessions.DefaultBranch)
				}
				if hint.Branch != "" && branch != hint.Branch {
					continue
				}
				scopes++
				rel := filepath.ToSlash(strings.TrimSpace(session.TranscriptPath))
				prepared, ok := snapshot.digests[rel]
				if !ok || prepared.err != nil {
					satisfied = false
					break
				}
				digest := prepared.digest
				ref, _ := conversationSessionRef(manifest.RepoKey, branch, hint.SessionID, digest)
				receipt, ok := receipts.receiptFor(ref)
				if !ok || receipt.InputDigest != digest {
					satisfied = false
					break
				}
			}
		}
		if !memoryHintConsumable(hint, scopes, satisfied) {
			continue
		}
		removed, err := removeMemoryHintIfCurrent(brainDir, hint)
		if err != nil {
			return stats, err
		}
		if removed {
			stats.HintsConsumed++
		}
	}
	inventory := loadMemoryJobInventory(brainDir)
	if err := memoryJobEnumerationError(inventory.Issues); err != nil {
		return stats, err
	}
	stats.JobsPruned, err = pruneMemoryJobsLocked(brainDir, inventory.Jobs, now)
	return stats, err
}

func runMemoryMaintenance(brainDir string, now time.Time) (memoryWorkerStats, error) {
	return runMemoryMaintenanceContext(context.Background(), brainDir, now)
}

func runMemoryMaintenanceContext(ctx context.Context, brainDir string, now time.Time) (memoryWorkerStats, error) {
	for attempt := 0; attempt < 2; attempt++ {
		snapshot, err := prepareMemoryReconcileSnapshot(ctx, brainDir)
		if err != nil {
			return memoryWorkerStats{}, err
		}
		var stats memoryWorkerStats
		err = brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
			var applyErr error
			stats, applyErr = maintainMemoryWorkerStateLocked(brainDir, now, snapshot)
			return applyErr
		})
		if err == nil || !strings.Contains(err.Error(), brainstore.SourceStaleCode) {
			return stats, err
		}
	}
	return memoryWorkerStats{}, fmt.Errorf("%s: manifest changed during maintenance", brainstore.SourceStaleCode)
}

// runMemoryProjectionLane performs source scanning outside the Brain write
// lock, then revalidates and publishes through the short atomic commit API.
type memoryClock func() time.Time

func fixedMemoryClock(now time.Time) memoryClock {
	return func() time.Time { return now }
}

func memoryClockNow(clock memoryClock) time.Time {
	if clock == nil {
		return time.Now().UTC()
	}
	return clock().UTC()
}

func runMemoryProjectionLane(ctx context.Context, brainDir string, now time.Time, owner string) (memoryWorkerStats, error) {
	return runMemoryProjectionLaneWithClock(ctx, brainDir, fixedMemoryClock(now), owner)
}

// A var so the claim-cap regression test can prove jobs beyond one pass's
// cap still settle without projecting 67 sessions under the race detector;
// the default is pinned by TestOverridableProductionBoundsKeepTheirDefaults.
var memoryProjectionClaimsPerPass = 64

func runMemoryProjectionLaneWithClock(ctx context.Context, brainDir string, clock memoryClock, owner string) (memoryWorkerStats, error) {
	var stats memoryWorkerStats
	reconcileSnapshot, err := prepareMemoryReconcileSnapshot(ctx, brainDir)
	if err != nil {
		return stats, err
	}
	var claimed []memoryJob
	claimAt := memoryClockNow(clock)
	err = brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		inventory := loadMemoryJobInventory(brainDir)
		if err := memoryJobEnumerationError(inventory.Issues); err != nil {
			return err
		}
		jobs := inventory.Jobs
		recovered, err := recoverStaleMemoryJobsLocked(brainDir, jobs, claimAt, owner)
		if err != nil {
			return err
		}
		stats.add(recovered)
		created, err := reconcileMemoryJobsLocked(brainDir, "worker", claimAt, reconcileSnapshot)
		if err != nil {
			return err
		}
		stats.JobsCreated = created
		inventory = loadMemoryJobInventory(brainDir)
		if err := memoryJobEnumerationError(inventory.Issues); err != nil {
			return err
		}
		jobs = inventory.Jobs
		for _, job := range runnableMemoryJobs(jobs, claimAt) {
			if job.Kind != memoryJobKindProjection {
				continue
			}
			if len(claimed) >= memoryProjectionClaimsPerPass {
				break
			}
			request, markerErr := loadMemoryCancellationRequest(brainDir, job.JobID)
			if markerErr != nil {
				stats.addHealthIssue(unreadableMemoryCancellation)
				if _, err := transitionMemoryJob(brainDir, job, memoryJobStateInvalid, claimAt, unreadableMemoryCancellation); err != nil {
					return err
				}
				continue
			}
			if request != nil {
				if _, err := settleUnclaimedMemoryJob(brainDir, job, memoryJobStateCancelled, claimAt, request); err != nil {
					return err
				}
				stats.JobsCancelled++
				for _, prior := range claimed {
					if _, restoreErr := restoreClaimedMemoryJob(brainDir, prior, memoryClockNow(clock)); restoreErr != nil {
						return restoreErr
					}
				}
				claimed = nil
				break
			}
			if job.State == memoryJobStateRetryable {
				job, err = transitionMemoryJob(brainDir, job, memoryJobStatePending, claimAt, "")
				if err != nil {
					return err
				}
			}
			// Reconciliation above revalidated this manifest under the same
			// write lock. Persist its receipt identity with the initial claim.
			job.ClaimProjection = reconcileSnapshot.projectionCommit
			running, err := transitionMemoryJob(brainDir, job, memoryJobStateRunning, claimAt, "")
			if err != nil {
				return err
			}
			running.OwnerToken = owner
			heartbeat := claimAt
			running.HeartbeatAt = &heartbeat
			if err := saveMemoryJob(brainDir, running); err != nil {
				return err
			}
			claimed = append(claimed, running)
		}
		return nil
	})
	if err != nil {
		return stats, err
	}
	if len(claimed) == 0 {
		maintenance, err := runMemoryMaintenanceContext(ctx, brainDir, memoryClockNow(clock))
		stats.add(maintenance)
		return stats, err
	}

	prepared, prepareErr := prepareBrainHistoryProjectionContext(ctx, brainDir, memoryClockNow(clock), nil)
	// Cancellation stops new work, but must not prevent settling an already
	// claimed job or removing its staging files. Keep background priority and
	// bound shutdown if another process is stuck in its atomic write.
	published := false
	// publishBrainHistoryProjectionLocked is the ONLY caller of
	// discardPreparedHistoryProjection, so every path that never reaches it
	// leaked the staged generation: withBrainWriteLock timing out with
	// memory_lock_busy, or an early return inside the closure below.
	// pruneInactiveHistoryGenerations walks only the generations directory,
	// never history/staging, so each contended worker pass left behind a full
	// copy of the history index permanently.
	publishAttempted := false
	defer func() {
		if prepareErr != nil || publishAttempted {
			return
		}
		_ = brainstore.WithBrainWriteLockSettlement(ctx, brainDir, func() error {
			return discardPreparedHistoryProjection(brainDir, prepared)
		})
	}()
	err = brainstore.WithBrainWriteLockSettlement(ctx, brainDir, func() error {
		cancelled := map[string]*memoryCancellationRequest{}
		for _, job := range claimed {
			request, err := loadMemoryCancellationRequest(brainDir, job.JobID)
			if err != nil {
				return err
			}
			if request != nil {
				cancelled[job.JobID] = request
			}
		}
		publishErr := prepareErr
		if publishErr == nil {
			publishAttempted = true
			_, publishErr = publishBrainHistoryProjectionLocked(brainDir, prepared, func() error {
				if err := ctx.Err(); err != nil {
					return errMemoryCancellationRequested
				}
				for _, job := range claimed {
					request, requestErr := loadMemoryCancellationRequest(brainDir, job.JobID)
					if requestErr != nil {
						return requestErr
					}
					if request != nil {
						return errMemoryCancellationRequested
					}
				}
				return nil
			})
			published = publishErr == nil
		}
		settledAt := memoryClockNow(clock)
		manifest, manifestErr := bmanifest.Load(brainDir)
		var receipts projectionState
		if published && manifestErr == nil && manifest.Sources != nil {
			receipts, _ = loadProjectionState(brainDir, manifest.Sources.History)
		}
		for _, claimedJob := range claimed {
			current, err := memoryJobByID(brainDir, claimedJob.JobID)
			if err != nil {
				return err
			}
			if current.State != memoryJobStateRunning || current.OwnerToken != owner {
				return fmt.Errorf("memory_state_corrupt: projection job ownership changed during execution")
			}
			request := cancelled[current.JobID]
			if request == nil {
				request, err = loadMemoryCancellationRequest(brainDir, current.JobID)
				if err != nil {
					return err
				}
			}
			if request != nil && !published {
				current.CancelRequestedAt = &request.RequestedAt
				if _, err := transitionMemoryJob(brainDir, current, memoryJobStateCancelled, settledAt, ""); err != nil {
					return err
				}
				if err := removeMemoryCancellationRequest(brainDir, current.JobID); err != nil {
					return err
				}
				stats.JobsCancelled++
				continue
			}
			if request != nil {
				// The commit callback already crossed the atomic replacement
				// boundary. Completion wins; the late marker is only cleanup.
				if err := removeMemoryCancellationRequest(brainDir, current.JobID); err != nil {
					return err
				}
			}
			switch {
			case !published && errors.Is(publishErr, errMemoryCancellationRequested):
				if _, err := restoreClaimedMemoryJob(brainDir, current, settledAt); err != nil {
					return err
				}
			case !published:
				if _, err := transitionMemoryJob(brainDir, current, memoryJobStateRetryable, settledAt, memoryOperationalError(publishErr)); err != nil {
					return err
				}
				stats.JobsRetried++
			default:
				receipt, ok := receipts.receiptFor(current.SessionRef)
				if ok && receipt.InputDigest == current.InputDigest {
					if _, err := transitionMemoryJob(brainDir, current, memoryJobStateComplete, settledAt, ""); err != nil {
						return err
					}
					stats.JobsCompleted++
				} else {
					if _, err := transitionMemoryJob(brainDir, current, memoryJobStateRetryable, settledAt, "memory_source_stale"); err != nil {
						return err
					}
					stats.JobsRetried++
				}
			}
		}
		if published {
			inventory := loadMemoryJobInventory(brainDir)
			if err := memoryJobEnumerationError(inventory.Issues); err != nil {
				return err
			}
			for _, job := range inventory.Jobs {
				// Only the owner (or the next recovery pass) settles a claim.
				// An unreadable cancellation can leave a different owner parked.
				if job.Kind != memoryJobKindProjection || job.State == memoryJobStateComplete || job.State == memoryJobStateExcluded || job.State == memoryJobStateRunning {
					continue
				}
				receipt, ok := receipts.receiptFor(job.SessionRef)
				if !ok || receipt.InputDigest != job.InputDigest {
					continue
				}
				request, markerErr := loadMemoryCancellationRequest(brainDir, job.JobID)
				if markerErr != nil {
					stats.addHealthIssue(unreadableMemoryCancellation)
				}
				if _, err := settleUnclaimedMemoryJob(brainDir, job, memoryJobStateComplete, settledAt, request); err != nil {
					return err
				}
				stats.JobsCompleted++
			}
		}
		return nil
	})
	if published {
		finalizePreparedHistoryProjectionContext(ctx, brainDir, prepared)
	}
	if err == nil {
		maintenance, maintenanceErr := runMemoryMaintenanceContext(ctx, brainDir, memoryClockNow(clock))
		stats.add(maintenance)
		if maintenanceErr != nil {
			err = maintenanceErr
		}
	}
	return stats, err
}

func newMemoryWorkerCommand(opts Options) *cobra.Command {
	var once bool
	var delay time.Duration
	var prepassFailures int
	cmd := &cobra.Command{
		Use:    "worker",
		Short:  "Run one bounded deterministic projection pass (hidden; hints/watch/startup launch it)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SetContext(brainstore.BackgroundWrites(cmd.Context()))
			if !once {
				return fmt.Errorf("only --once is supported")
			}
			if delay < 0 || delay > 2*time.Hour {
				return fmt.Errorf("worker delay must be between 0 and 2h")
			}
			if prepassFailures < 0 {
				return fmt.Errorf("worker prepass failure count must not be negative")
			}
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			repoDir, local, err := base.ResolveLocalTargetRepoDir(cmd.Context(), opts.Runner, agentSurfaceTarget(opts, nil))
			if err != nil {
				return err
			}
			if !local {
				return fmt.Errorf("memory worker requires a local repository")
			}
			// Wait out everything beyond the last minute BEFORE taking the
			// scheduler lease. Holding it across the whole wait made one
			// backed-off job freeze every other launch for this Brain (see
			// memoryWorkerMaxLeaseSleep); nothing is lost by yielding here,
			// because a contender that wins the lease meanwhile does the same
			// work, and this process then finds nothing to do.
			leaseSleep := delay
			if unleased := delay - memoryWorkerMaxLeaseSleep; unleased > 0 {
				leaseSleep = memoryWorkerMaxLeaseSleep
				timer := time.NewTimer(unleased)
				select {
				case <-timer.C:
				case <-cmd.Context().Done():
					timer.Stop()
					return cmd.Context().Err()
				}
				timer.Stop()
			}
			// Checked after the unleased wait so a worker that went to sleep
			// before `stop` still wakes into the pause, without touching
			// coordinator state. No relaunch is scheduled: the durable hints
			// remain for the next launch after `start` (a hook or watch
			// pass) to drain.
			if base.BackgroundPaused(opts.Env) {
				return cmdutil.WriteJSON(cmd, memoryWorkerStats{Paused: true})
			}
			coordinator, err := acquireMemoryCoordinator(storage.BrainDir, opts.Now().UTC(), opts.Version)
			if err != nil {
				if strings.Contains(err.Error(), "memory_worker_active") {
					return cmdutil.WriteJSON(cmd, memoryWorkerStats{AlreadyActive: true})
				}
				return err
			}
			outcome := "complete"
			var relaunchDelay *time.Duration
			relaunchPrepassFailures := 0
			defer func() {
				coordinator.close(opts.Now().UTC(), outcome)
				if relaunchDelay != nil {
					_ = memoryWorkerLaunchAfter(repoDir, *relaunchDelay, relaunchPrepassFailures)
				}
			}()
			clock := memoryClock(opts.Now)
			stopHeartbeat := coordinator.startHeartbeat(5*time.Second, clock)
			heartbeatStopped := false
			defer func() {
				if !heartbeatStopped {
					stopHeartbeat()
				}
			}()
			if err := coordinator.heartbeat(opts.Now().UTC()); err != nil {
				outcome = "failed"
				return err
			}
			// The last stretch of a delayed retry owns the coordinator. This is
			// the scheduler lease: repeated startup/watch notifications can
			// launch contenders, but they fail fast instead of accumulating
			// detached sleepers that all wake for the same retry. Only this
			// bounded tail is held; anything longer was waited out above,
			// unleased.
			if leaseSleep > 0 {
				timer := time.NewTimer(leaseSleep)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-cmd.Context().Done():
					outcome = "cancelled"
					return cmd.Context().Err()
				}
			}
			// Again after the leased tail: a `stop` during it must still win.
			if base.BackgroundPaused(opts.Env) {
				outcome = "cancelled"
				return cmdutil.WriteJSON(cmd, memoryWorkerStats{Paused: true})
			}
			var stats memoryWorkerStats
			var prepassRetry *time.Duration
			if err := memoryWorkerPrepass(cmd.Context(), opts, repoDir); err != nil {
				// The durable hint remains. Continue with already-exported work and
				// schedule another bounded prepass instead of hiding the failure.
				stats.PrepassFailed = true
				// A pass that could not export new sessions did not do what it
				// was launched to do. Say so: reporting "complete" here is what
				// let 1285 consecutive failures accumulate with every health
				// surface showing a healthy last outcome.
				outcome = memoryWorkerOutcomeDegraded
				// Record WHY. Without it the log says a pass failed and the
				// backoff relaunches for two hours, leaving a reader a retry
				// storm with no cause attached to any of it.
				// `entire memory worker --json` is pasted into issues, so the
				// same redaction the durable log applies is applied here.
				stats.PrepassError = base.RedactText(err.Error())
				_ = appendMemoryWorkerLogReason(storage.BrainDir, opts.Now().UTC(), "prepass_failed", coordinator.token, err.Error())
				failures := prepassFailures + 1
				// Some failures are durable: no retry changes the bytes on
				// disk. A retired manifest field is the one measured here --
				// it burned a full 1m..30m chain per repository, every chain
				// ending exactly where it started, each pending retry a live
				// sleeping process rather than a timer.
				if durable := errDurablePrepassFailure(err); durable {
					stats.PrepassGaveUp = true
					stats.PrepassError = durablePrepassMessage(err)
					_ = appendMemoryWorkerLogReason(storage.BrainDir, opts.Now().UTC(), "prepass_gave_up", coordinator.token, stats.PrepassError)
				} else if retry, ok := memoryWorkerPrepassRetry(failures); ok {
					prepassRetry = &retry
					relaunchPrepassFailures = failures
				} else {
					// The chain has retried for as long as it is worth retrying.
					// Stop relaunching for this reason; the degraded outcome and
					// this event are the durable record, and the next lifecycle
					// hint starts a fresh chain.
					stats.PrepassGaveUp = true
					_ = appendMemoryWorkerLog(storage.BrainDir, opts.Now().UTC(), "prepass_gave_up", coordinator.token)
				}
			}
			projectionStats, err := runMemoryProjectionLaneWithClock(cmd.Context(), storage.BrainDir, clock, coordinator.token)
			if err != nil {
				outcome = "failed"
				return err
			}
			stats.add(projectionStats)
			if err := coordinator.heartbeat(opts.Now().UTC()); err != nil {
				outcome = "failed"
				return err
			}
			if next, ok, err := nextMemoryWorkerDelay(storage.BrainDir, opts.Now().UTC()); err != nil {
				outcome = "failed"
				return err
			} else if ok && (relaunchDelay == nil || next < *relaunchDelay) {
				relaunchDelay = &next
			}
			// The prepass retry is the last relaunch candidate, and the soonest
			// one still wins. Vector continuation and a pending job are
			// self-terminating reasons to come back; the prepass is not, which
			// is why only it carries a failure count forward. A chain that has
			// given up contributes no candidate at all, so a permanently broken
			// prepass stops being a reason to relaunch.
			if prepassRetry != nil && (relaunchDelay == nil || *prepassRetry < *relaunchDelay) {
				relaunchDelay = prepassRetry
			}
			stopHeartbeat()
			heartbeatStopped = true
			for _, issue := range coordinator.healthIssuesSnapshot() {
				stats.addHealthIssue(issue)
			}
			return cmdutil.WriteJSON(cmd, stats)
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "Run one pass and exit")
	cmd.Flags().DurationVar(&delay, "delay", 0, "Delay before running (internal retry scheduler)")
	cmd.Flags().IntVar(&prepassFailures, "prepass-failures", 0, "Consecutive prepass failures already seen in this relaunch chain (internal retry scheduler)")
	_ = cmd.Flags().MarkHidden("prepass-failures")
	return cmd
}

func (s *memoryWorkerStats) add(other memoryWorkerStats) {
	s.JobsCreated += other.JobsCreated
	s.JobsCompleted += other.JobsCompleted
	s.JobsRetried += other.JobsRetried
	s.JobsRecovered += other.JobsRecovered
	s.JobsCancelled += other.JobsCancelled
	s.JobsPruned += other.JobsPruned
	s.HintsConsumed += other.HintsConsumed
	s.AlreadyActive = s.AlreadyActive || other.AlreadyActive
	s.PrepassFailed = s.PrepassFailed || other.PrepassFailed
	s.PrepassGaveUp = s.PrepassGaveUp || other.PrepassGaveUp
	s.HealthDegraded = s.HealthDegraded || other.HealthDegraded
	for _, issue := range other.HealthIssues {
		s.addHealthIssue(issue)
	}
}

func (s *memoryWorkerStats) addHealthIssue(code string) {
	if code == "" {
		return
	}
	s.HealthDegraded = true
	for _, existing := range s.HealthIssues {
		if existing == code {
			return
		}
	}
	s.HealthIssues = append(s.HealthIssues, code)
}

func newMemoryReconcileCommand(opts Options) *cobra.Command {
	var dryRun, jsonOut bool
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "Compare canonical sessions with projection receipts and enqueue missing work",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			startedAt := opts.Now().UTC()
			receipt := newMemoryOperationReceipt("reconcile", startedAt)
			receipt.DryRun = dryRun
			fail := func(cause error) error {
				return finishMemoryOperationFailure(cmd, &receipt, jsonOut, opts.Now(), cause)
			}
			plannedCreated, err := reconcileMemoryJobsForAdmin(cmd.Context(), storage.BrainDir, "manual", startedAt, dryRun, &receipt)
			if err != nil {
				return fail(err)
			}
			jobsCreated := plannedCreated
			jobsWouldCreate := 0
			if dryRun {
				jobsCreated = 0
				jobsWouldCreate = plannedCreated
			}
			return emitMemoryOperationSuccess(cmd, &receipt, jsonOut, opts.Now().UTC(), func(receipt memoryOperationReceipt) any {
				return map[string]any{
					"receipt": receipt, "jobs_created": jobsCreated,
					"jobs_would_create": jobsWouldCreate, "jobs_changed": len(receipt.Artifacts),
				}
			}, func(out io.Writer, receipt memoryOperationReceipt) {
				if dryRun {
					fmt.Fprintf(out, "reconcile would enqueue %d jobs (%d state changes)\n", jobsWouldCreate, len(receipt.Artifacts))
					return
				}
				fmt.Fprintf(out, "reconcile enqueued %d jobs\n", jobsCreated)
			})
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report reconciliation transitions without changing durable work")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}

func newMemoryStatusCommand(opts Options) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Report hint, job, and projection-receipt health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			snapshot := memoryReadOnlyHealth(storage.BrainDir, opts.Now().UTC())
			payload := snapshot.Payload
			if projection, ok := payload["projection_receipts"].(map[string]any); ok {
				if generated, ok := projection["generated_at"]; ok {
					payload["receipts_generated_at"] = generated
				}
			}
			if jsonOut {
				return cmdutil.WriteJSON(cmd, payload)
			}
			return writeMemoryStatusText(cmd, payload)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}

// writeMemoryStatusText renders the exact JSON contract as a deterministic
// human-readable tree. Normalizing through encoding/json keeps structs,
// omitempty fields, numbers, and future payload sections in parity with
// --json; sorted map keys prevent Go map iteration from changing the output.
func writeMemoryStatusText(cmd *cobra.Command, payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode memory status for text rendering: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var normalized map[string]any
	if err := decoder.Decode(&normalized); err != nil {
		return fmt.Errorf("normalize memory status for text rendering: %w", err)
	}
	return cmdutil.WriteText(cmd, func(out io.Writer) {
		renderMemoryStatusMap(out, normalized, 0)
	})
}

func renderMemoryStatusMap(out io.Writer, values map[string]any, depth int) {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	indent := strings.Repeat("  ", depth)
	for _, key := range keys {
		value := values[key]
		switch nested := value.(type) {
		case map[string]any:
			if len(nested) == 0 {
				fmt.Fprintf(out, "%s%s: {}\n", indent, key)
				continue
			}
			fmt.Fprintf(out, "%s%s:\n", indent, key)
			renderMemoryStatusMap(out, nested, depth+1)
		case []any:
			if len(nested) == 0 {
				fmt.Fprintf(out, "%s%s: []\n", indent, key)
				continue
			}
			fmt.Fprintf(out, "%s%s:\n", indent, key)
			renderMemoryStatusSlice(out, nested, depth+1)
		default:
			fmt.Fprintf(out, "%s%s: %s\n", indent, key, memoryStatusScalar(value))
		}
	}
}

func renderMemoryStatusSlice(out io.Writer, values []any, depth int) {
	indent := strings.Repeat("  ", depth)
	for _, value := range values {
		switch nested := value.(type) {
		case map[string]any:
			if len(nested) == 0 {
				fmt.Fprintf(out, "%s- {}\n", indent)
				continue
			}
			fmt.Fprintf(out, "%s-\n", indent)
			renderMemoryStatusMap(out, nested, depth+1)
		case []any:
			if len(nested) == 0 {
				fmt.Fprintf(out, "%s- []\n", indent)
				continue
			}
			fmt.Fprintf(out, "%s-\n", indent)
			renderMemoryStatusSlice(out, nested, depth+1)
		default:
			fmt.Fprintf(out, "%s- %s\n", indent, memoryStatusScalar(value))
		}
	}
}

func memoryStatusScalar(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		// The tree was already normalized through JSON, so this is defensive
		// only. Keep the field visible even if a future decoder value cannot be
		// re-encoded.
		return "null"
	}
	return string(encoded)
}

func newMemoryJobsCommand(opts Options) *cobra.Command {
	var state, sessionRef, sessionID, kind string
	var limit int
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "jobs",
		Short: "List content-free work metadata",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit < 1 || limit > 1000 {
				return fmt.Errorf("limit must be between 1 and 1000")
			}
			if state != "" && !validMemoryJobState(state) {
				return fmt.Errorf("unknown memory job state %q", state)
			}
			if kind != "" && !validMemoryJobKind(kind) {
				return fmt.Errorf("unknown memory job kind %q", kind)
			}
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			// This is a deliberately partial leaf-read surface: directory names
			// are inventoried to the shared ceiling, but job files are opened only
			// until the requested number of matching records has been decoded.
			inventory := loadMemoryJobInventoryPage(storage.BrainDir, limit, func(job memoryJob) bool {
				if state != "" && job.State != state {
					return false
				}
				if sessionRef != "" && job.SessionRef != sessionRef {
					return false
				}
				if sessionID != "" && job.SessionID != sessionID {
					return false
				}
				return kind == "" || job.Kind == kind
			})
			jobs := inventory.Jobs
			if len(jobs) > limit {
				jobs = jobs[:limit]
			}
			if jobs == nil {
				jobs = []memoryJob{}
			}
			if jsonOut {
				return cmdutil.WriteJSON(cmd, map[string]any{"jobs": jobs, "state_issues": inventory.Issues, "inventory_entries_observed": inventory.EntriesObserved, "inventory_entries_scanned": inventory.EntriesScanned, "inventory_truncated": inventory.Truncated, "inventory_scan_complete": inventory.ScanComplete, "inventory_degraded": inventory.Degraded})
			}
			return cmdutil.WriteText(cmd, func(out io.Writer) {
				for _, job := range jobs {
					errorCode := ""
					if job.Error != nil {
						errorCode = job.Error.Code
					}
					fmt.Fprintf(out, "%-16s %s  session %s  attempt %d  %s\n", job.State, job.JobID, job.SessionID, job.Attempt, errorCode)
				}
				for _, issue := range inventory.Issues {
					fmt.Fprintf(out, "%-16s %s  %s\n", issue.Code, issue.File, "left untouched")
				}
				if !inventory.ScanComplete {
					fmt.Fprintf(out, "showing a bounded partial inventory (%d entries observed, %d leaves scanned)\n", inventory.EntriesObserved, inventory.EntriesScanned)
				}
			})
		},
	}
	cmd.Flags().StringVar(&state, "state", "", "Filter by job state")
	cmd.Flags().StringVar(&sessionRef, "session-ref", "", "Filter by canonical session reference")
	cmd.Flags().StringVar(&sessionID, "session-id", "", "Filter by raw session id")
	cmd.Flags().StringVar(&kind, "kind", "", "Filter by job kind")
	cmd.Flags().IntVar(&limit, "limit", 100, "Maximum jobs to return (1-1000)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}

func memoryJobsForSelector(brainDir, jobID, sessionRef string) ([]memoryJob, error) {
	jobID = strings.TrimSpace(jobID)
	sessionRef = strings.TrimSpace(sessionRef)
	if (jobID == "") == (sessionRef == "") {
		return nil, fmt.Errorf("provide exactly one job id or --session-ref")
	}
	inventory := loadMemoryJobInventory(brainDir)
	if err := memoryJobEnumerationError(inventory.Issues); err != nil {
		return nil, err
	}
	if jobID != "" {
		if issue, affected := inventory.issueForJobID(jobID); affected {
			return nil, &memoryStateLoadError{Issues: []memoryStateIssue{issue}}
		}
	} else {
		if issue, affected := inventory.issueForSessionRef(sessionRef); affected {
			return nil, &memoryStateLoadError{Issues: []memoryStateIssue{issue}}
		}
		// A bulk session selector cannot prove completeness when a damaged leaf
		// has no readable session identity. Exact job-id selection can isolate an
		// unrelated filename; session selection must fail closed instead of
		// silently mutating only the visible subset.
		for _, issue := range inventory.Issues {
			if strings.TrimSpace(issue.sessionRef) == "" {
				return nil, &memoryStateLoadError{Issues: []memoryStateIssue{issue}}
			}
		}
	}
	var selected []memoryJob
	for _, job := range inventory.Jobs {
		if (jobID != "" && job.JobID == jobID) || (sessionRef != "" && job.SessionRef == sessionRef) {
			selected = append(selected, job)
		}
	}
	if len(selected) == 0 {
		if jobID != "" {
			return nil, fmt.Errorf("%s: job %s not found", brainstore.SourceStaleCode, jobID)
		}
		return nil, fmt.Errorf("%s: no jobs found for session-ref %s", brainstore.SourceStaleCode, sessionRef)
	}
	return selected, nil
}

func memoryJobByID(brainDir, jobID string) (memoryJob, error) {
	inventory := loadMemoryJobInventory(brainDir)
	if err := memoryJobEnumerationError(inventory.Issues); err != nil {
		return memoryJob{}, err
	}
	if issue, affected := inventory.issueForJobID(jobID); affected {
		return memoryJob{}, &memoryStateLoadError{Issues: []memoryStateIssue{issue}}
	}
	for _, job := range inventory.Jobs {
		if job.JobID == jobID {
			return job, nil
		}
	}
	return memoryJob{}, fmt.Errorf("job %s not found", jobID)
}

func requestRunningMemoryJobCancellationVerified(brainDir string, observed memoryJob, now time.Time) error {
	return brainstore.WithBrainWriteLock(brainDir, func() error {
		current, err := memoryJobByID(brainDir, observed.JobID)
		if err != nil {
			return err
		}
		if current.State != memoryJobStateRunning || current.OwnerToken != observed.OwnerToken {
			if err := removeMemoryCancellationRequest(brainDir, observed.JobID); err != nil {
				return err
			}
			return fmt.Errorf("%s: job %s already crossed its commit boundary", brainstore.CancelTooLateCode, observed.JobID)
		}
		_, err = requestMemoryJobCancellation(brainDir, current, now)
		return err
	})
}

// These narrow seams exercise the receipt contract at atomic-write ambiguity
// boundaries. Production uses the state helpers directly; tests can model a
// helper that committed its rename but returned a later sync error.
var (
	memoryAdminTransitionJob       = transitionMemoryJob
	memoryAdminRequestCancellation = requestMemoryJobCancellation
	memoryAdminRemoveCancellation  = removeMemoryCancellationRequest
)

func newMemoryRetryCommand(opts Options) *cobra.Command {
	var sessionRef string
	var dryRun, jsonOut bool
	cmd := &cobra.Command{
		Use:   "retry [job-id]",
		Short: "Move failed or invalid work to pending; repeated pending retries are idempotent",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selectedSessionRef := strings.TrimSpace(sessionRef)
			selectedJobID := ""
			if len(args) == 1 {
				selectedJobID = strings.TrimSpace(args[0])
			}
			if (selectedJobID == "") == (selectedSessionRef == "") {
				return fmt.Errorf("provide exactly one job id or --session-ref")
			}
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			startedAt := opts.Now().UTC()
			receipt := newMemoryOperationReceipt("retry", startedAt)
			receipt.DryRun = dryRun
			receipt.SessionRef = selectedSessionRef
			fail := func(cause error) error {
				return finishMemoryOperationFailure(cmd, &receipt, jsonOut, opts.Now(), cause)
			}
			matched, eligible := 0, 0
			retry := func() error {
				jobs, err := memoryJobsForSelector(storage.BrainDir, selectedJobID, receipt.SessionRef)
				if err != nil {
					return err
				}
				matched = len(jobs)
				for _, job := range jobs {
					receipt.JobIDs = append(receipt.JobIDs, job.JobID)
				}
				for _, job := range jobs {
					switch job.State {
					case memoryJobStatePending:
						receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
							Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: job.State,
						})
						eligible++
					case memoryJobStateRetryable, memoryJobStateInvalid:
						artifactIndex := len(receipt.Artifacts)
						newState := memoryJobStatePending
						if !dryRun {
							newState = "write_outcome_unknown"
						}
						receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
							Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: newState,
						})
						if !dryRun {
							job.AvailableAt = startedAt
							if _, err = memoryAdminTransitionJob(storage.BrainDir, job, memoryJobStatePending, startedAt, ""); err != nil {
								return err
							}
							receipt.Artifacts[artifactIndex].NewState = memoryJobStatePending
						}
						eligible++
					default:
						receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
							Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: job.State,
						})
						continue
					}
				}
				if eligible == 0 {
					return fmt.Errorf("%s: no retryable_error, invalid, or already-pending jobs matched", brainstore.SourceStaleCode)
				}
				return nil
			}
			if dryRun {
				err = retry()
			} else {
				err = brainstore.WithBrainWriteLockContext(cmd.Context(), storage.BrainDir, retry)
			}
			if err != nil {
				return fail(err)
			}
			return emitMemoryOperationSuccess(cmd, &receipt, jsonOut, opts.Now().UTC(), func(receipt memoryOperationReceipt) any {
				return map[string]any{"receipt": receipt, "jobs_matched": matched, "jobs_eligible": eligible}
			}, func(out io.Writer, receipt memoryOperationReceipt) {
				if receipt.DryRun {
					fmt.Fprintf(out, "retry dry-run: %d job(s) matched, %d eligible\n", matched, eligible)
					return
				}
				fmt.Fprintf(out, "retry: %d job(s) matched, %d now pending\n", matched, eligible)
			})
		},
	}
	cmd.Flags().StringVar(&sessionRef, "session-ref", "", "Retry eligible jobs for this canonical session reference")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report eligible retry transitions without changing durable work")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}

func newMemoryCancelCommand(opts Options) *cobra.Command {
	var sessionRef string
	var dryRun, jsonOut bool
	cmd := &cobra.Command{
		Use:   "cancel [job-id]",
		Short: "Cancel work cooperatively; repeats are idempotent unless completion already won",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			selectedSessionRef := strings.TrimSpace(sessionRef)
			selectedJobID := ""
			if len(args) == 1 {
				selectedJobID = strings.TrimSpace(args[0])
			}
			if (selectedJobID == "") == (selectedSessionRef == "") {
				return fmt.Errorf("provide exactly one job id or --session-ref")
			}
			storage, err := resolveSessionsBrain(cmd.Context(), opts)
			if err != nil {
				return err
			}
			startedAt := opts.Now().UTC()
			receipt := newMemoryOperationReceipt("cancel", startedAt)
			receipt.DryRun = dryRun
			receipt.SessionRef = selectedSessionRef
			fail := func(cause error) error {
				return finishMemoryOperationFailure(cmd, &receipt, jsonOut, opts.Now(), cause)
			}
			matched, eligible := 0, 0
			cancel := func() error {
				jobs, err := memoryJobsForSelector(storage.BrainDir, selectedJobID, receipt.SessionRef)
				if err != nil {
					return err
				}
				matched = len(jobs)
				for _, job := range jobs {
					receipt.JobIDs = append(receipt.JobIDs, job.JobID)
				}
				if selectedJobID != "" && len(jobs) == 1 && jobs[0].State == memoryJobStateComplete {
					receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
						Path: memoryJobRel(jobs[0].JobID), PriorState: memoryJobStateComplete, NewState: memoryJobStateComplete,
					})
					return fmt.Errorf("%s: job %s already completed", brainstore.CancelTooLateCode, jobs[0].JobID)
				}
				for _, job := range jobs {
					switch job.State {
					case memoryJobStatePending, memoryJobStateRetryable, memoryJobStateInvalid:
						artifactIndex := len(receipt.Artifacts)
						newState := memoryJobStateCancelled
						if !dryRun {
							newState = "write_outcome_unknown"
						}
						receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
							Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: newState,
						})
						if !dryRun {
							_, err = memoryAdminTransitionJob(storage.BrainDir, job, memoryJobStateCancelled, startedAt, "")
							if err == nil {
								receipt.Artifacts[artifactIndex].NewState = memoryJobStateCancelled
							}
						}
					case memoryJobStateRunning:
						request, requestErr := loadMemoryCancellationRequest(storage.BrainDir, job.JobID)
						if requestErr != nil {
							return requestErr
						}
						prior := "absent"
						if request != nil {
							prior = "requested"
						}
						artifactIndex := len(receipt.Artifacts)
						newState := "requested"
						if !dryRun && request == nil {
							newState = "write_outcome_unknown"
						}
						receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
							Path: memoryCancellationRel(job.JobID), PriorState: prior, NewState: newState,
						})
						if !dryRun && request == nil {
							_, err = memoryAdminRequestCancellation(storage.BrainDir, job, startedAt)
							if err == nil {
								receipt.Artifacts[artifactIndex].NewState = "requested"
							}
						}
					default:
						receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
							Path: memoryJobRel(job.JobID), PriorState: job.State, NewState: job.State,
						})
						request, requestErr := loadMemoryCancellationRequest(storage.BrainDir, job.JobID)
						if requestErr != nil {
							return requestErr
						}
						if request != nil {
							if job.State == memoryJobStateSuperseded {
								// Older workers could retire a claimed job while its
								// cancellation was still pending. Persist the hold
								// before cleaning up the original request.
								outcome, err := supersededCancellationOutcome(storage.BrainDir, job, request)
								if err != nil {
									return err
								}
								artifact := &receipt.Artifacts[len(receipt.Artifacts)-1]
								artifact.NewState = outcome
								if !dryRun {
									artifact.NewState = "write_outcome_unknown"
									if outcome == memoryJobStateComplete {
										_, err = settleUnclaimedMemoryJob(storage.BrainDir, job, outcome, startedAt, nil)
									} else {
										job.CancelRequestedAt = &request.RequestedAt
										_, err = memoryAdminTransitionJob(storage.BrainDir, job, outcome, startedAt, "")
									}
									if err != nil {
										return err
									}
									artifact.NewState = outcome
								}
							}
							artifactIndex := len(receipt.Artifacts)
							newState := "absent"
							if !dryRun {
								newState = "write_outcome_unknown"
							}
							receipt.Artifacts = append(receipt.Artifacts, memoryReceiptArtifact{
								Path: memoryCancellationRel(job.JobID), PriorState: "requested", NewState: newState,
							})
							if !dryRun {
								if err := memoryAdminRemoveCancellation(storage.BrainDir, job.JobID); err != nil {
									return err
								}
								receipt.Artifacts[artifactIndex].NewState = "absent"
							}
							eligible++
						}
						continue
					}
					if err != nil {
						return err
					}
					eligible++
				}
				return nil
			}
			if dryRun {
				err = cancel()
			} else {
				err = brainstore.WithBrainWriteLockContext(cmd.Context(), storage.BrainDir, cancel)
			}
			if err != nil {
				return fail(err)
			}
			return emitMemoryOperationSuccess(cmd, &receipt, jsonOut, opts.Now().UTC(), func(receipt memoryOperationReceipt) any {
				return map[string]any{"receipt": receipt, "jobs_matched": matched, "jobs_eligible": eligible}
			}, func(out io.Writer, receipt memoryOperationReceipt) {
				if receipt.DryRun {
					fmt.Fprintf(out, "cancel dry-run: %d job(s) matched, %d eligible\n", matched, eligible)
					return
				}
				fmt.Fprintf(out, "cancel: %d job(s) matched, %d affected\n", matched, eligible)
			})
		},
	}
	cmd.Flags().StringVar(&sessionRef, "session-ref", "", "Cancel eligible jobs for this canonical session reference")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report eligible cancellation transitions without changing durable work")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	return cmd
}
