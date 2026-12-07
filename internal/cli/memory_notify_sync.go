package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/spf13/cobra"
)

// notifyHostedFactsSync is a test seam over hostedFactsSyncAndPull.
var notifyHostedFactsSync = hostedFactsSyncAndPull

// memoryPushWorkLaunch spawns `memory push-work` detached, the same shape as
// memoryWorkerLaunch: `memory notify` is a fast content-free hint and must
// never carry the upload's network round trips inline — a host adapter may
// invoke it synchronously. The child runs with the worker-origin environment
// so nothing it shells out to re-notifies. Injectable for tests; a launch
// failure never fails the host.
var memoryPushWorkLaunch = func(repoDir, branch, pushed, remote string) error {
	args := []string{"memory", "push-work"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	if pushed != "" {
		args = append(args, "--pushed", pushed)
	}
	if remote != "" {
		args = append(args, "--remote", remote)
	}
	return launchDetachedSelf(repoDir, args...)
}

// newMemoryPushWorkCommand is the detached half of the push hint: notify
// dispatches this verb, and this verb uploads pending fact versions.
// Hidden — it is an internal dispatch target, not a user surface.
func newMemoryPushWorkCommand(opts Options) *cobra.Command {
	var branch, pushed, remote string
	cmd := &cobra.Command{
		Use:    "push-work",
		Hidden: true,
		Short:  "Sync pending memories for a commit or push event (internal)",
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// One repo resolution: resolveSessionsBrain would run the same
			// resolveLocalTargetRepoDir again internally, a redundant git
			// spawn on every push.
			repoDir, local, err := base.ResolveLocalTargetRepoDir(cmd.Context(), opts.Runner, agentSurfaceTarget(opts, nil))
			if err != nil || !local {
				return nil // no local repo: silence, never an error
			}
			storage, err := repoStoragePaths(cmd.Context(), opts.Runner, opts.Env, repoDir)
			if err != nil {
				return err
			}
			tips := splitPushedTips(pushed)
			if len(tips) > 0 && !pushRemoteIsPrimary(cmd.Context(), opts, repoDir, remote) {
				// A push to a fork delivers commits the hosted mirror never
				// sees: its SHAs must not qualify anchors. The plain
				// refs/remotes rule still applies.
				tips = nil
			}
			syncHostedMemoriesOnEvent(cmd.Context(), cmd.ErrOrStderr(), opts, repoDir, storage, strings.TrimSpace(branch), tips...)
			return nil
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "Captured branch when the host knows it")
	cmd.Flags().StringVar(&pushed, "pushed", "", "Comma-separated local SHAs from the pre-push ref list")
	cmd.Flags().StringVar(&remote, "remote", "", "URL of the remote the push targets")
	return cmd
}

// pushRemoteIsPrimary reports whether the pre-push remote URL is the repo's
// origin URL. ponytail: origin-as-primary heuristic, shared with the
// containment scan of refs/remotes/origin — the hosted mirror tracks the
// repo's canonical remote, which this assumes is named origin. A clone whose
// canonical remote is NOT named origin therefore holds commit-anchored
// memories indefinitely; the hold is visible (sync warning, status
// held_pending), and the upgrade path is server-side anchor validation or a
// configurable primary-remote name.
func pushRemoteIsPrimary(ctx context.Context, opts Options, repoDir, remote string) bool {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return false
	}
	// The hook reports the URL git pushes to, which is origin's push URL when
	// one is configured separately from the fetch URL — accept either.
	for _, args := range [][]string{
		{"remote", "get-url", "origin"},
		{"remote", "get-url", "--push", "origin"},
	} {
		out, _, err := opts.Runner.Run(ctx, repoDir, "git", args...)
		if err == nil && strings.TrimSpace(string(out)) == remote {
			return true
		}
	}
	return false
}

// splitPushedTips splits the hook's comma list. Values are data; containment
// hex-validates each before any reaches git argv.
func splitPushedTips(pushed string) []string {
	var tips []string
	for _, tip := range strings.Split(pushed, ",") {
		if tip = strings.TrimSpace(tip); tip != "" {
			tips = append(tips, tip)
		}
	}
	return tips
}

// syncHostedMemoriesOnEvent flushes available memories on an explicit event. There
// is no timer throttle: pushHostedFacts serializes uploads and deduplicates
// acknowledged record versions. Failures remain pending until another event.
// The store is repo-wide, so one sync covers every branch's records; the
// branch argument survives only as the host's hint for the detached dispatch.
func syncHostedMemoriesOnEvent(ctx context.Context, errW io.Writer, opts Options, repoDir string, storage repoStorage, _ string, pushedTips ...string) bool {
	if base.BrainNoEgressMode() {
		return false
	}
	if binding, present, err := brainstore.ReadHostedRepoBinding(storage.BrainDir); err != nil || (present && (binding.OptedOut || binding.NoAccessUntil.After(opts.Now().UTC()))) {
		return false
	}
	if _, err := notifyHostedFactsSync(ctx, errW, opts, repoDir, storage, pushedTips...); err != nil {
		fmt.Fprintf(errW, "memory sync failed (pending until the next sync): %v\n", err)
	}
	return true
}
