package cli

import (
	"context"
	"strings"

	"github.com/entireio/entire-brain/factmerge"
)

// anchorContainment decides which records the hosted push may publish: a
// record whose anchors cite a commit the remote does not have would become an
// orphan on the server (COR-2435; the reconciler burns its replication grace
// on it and records anchor_object_missing). A commit qualifies when it is
// reachable from an ORIGIN remote-tracking ref, or from a tip in the pre-push
// ref list — the hook passes those so memories ride the same push that delivers
// their commits (the trail invariant). Held records stay in the local store
// and retry on every later sync event; pushing their branch makes them
// eligible.
//
// Fail closed: a commit this clone cannot positively confirm as pushed holds
// its record. A commit missing locally may be hosted already (a teammate's
// fact pulled down), and then holding it loses nothing — the server has it.
type anchorContainment struct {
	runner     CommandRunner
	repoDir    string
	pushedTips []string
	verdicts   map[string]bool
}

func newAnchorContainment(runner CommandRunner, repoDir string, pushedTips []string) *anchorContainment {
	tips := make([]string, 0, len(pushedTips))
	for _, tip := range pushedTips {
		tip = strings.TrimSpace(tip)
		// Tips are data from a hook argument: hex object ids only, so a
		// crafted value can never reach git argv as an option.
		if verifyCommitIDPattern.MatchString(tip) {
			tips = append(tips, tip)
		}
	}
	return &anchorContainment{runner: runner, repoDir: repoDir, pushedTips: tips, verdicts: map[string]bool{}}
}

func (c *anchorContainment) publishable(ctx context.Context, rec factmerge.Record) bool {
	// Retirements and supersessions always propagate: holding one would leave
	// the server and teammates serving the active version. Non-active records
	// never feed reconciliation, so their anchors cannot cause grace burns.
	if rec.Status != factmerge.StatusActive {
		return true
	}
	for _, anchor := range rec.Provenance {
		commit := strings.TrimSpace(anchor.Commit)
		if commit == "" {
			continue
		}
		// Legacy records can carry junk in the commit field; the server never
		// fetches those, so they are not a containment concern.
		if !verifyCommitIDPattern.MatchString(commit) {
			continue
		}
		if !c.reachable(ctx, commit) {
			return false
		}
	}
	return true
}

func (c *anchorContainment) reachable(ctx context.Context, commit string) bool {
	if verdict, ok := c.verdicts[commit]; ok {
		return verdict
	}
	verdict := c.check(ctx, commit)
	c.verdicts[commit] = verdict
	return verdict
}

func (c *anchorContainment) check(ctx context.Context, commit string) bool {
	// Guard against promisor lazy fetches like every other anchor read:
	// containment is defined over locally retained refs, never the network.
	if _, _, err := runCheckpointGitWithPolicy(ctx, c.runner, c.repoDir, true, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return false
	}
	// Only origin's remote-tracking refs count — the same primary-remote
	// heuristic as pushRemoteIsPrimary. A commit a FORK remote tracks never
	// reached the hosted mirror, so refs/remotes as a whole would reopen the
	// orphan hole the pushed-tips guard closes.
	stdout, _, err := runCheckpointGitWithPolicy(ctx, c.runner, c.repoDir, true, "for-each-ref", "--format=%(refname)", "--contains", commit, "refs/remotes/origin")
	if err == nil && strings.TrimSpace(string(stdout)) != "" {
		return true
	}
	for _, tip := range c.pushedTips {
		// Exit 0 means ancestor (or equal); exit 1 surfaces as an error and
		// means no.
		if _, _, err := runCheckpointGitWithPolicy(ctx, c.runner, c.repoDir, true, "merge-base", "--is-ancestor", commit, tip); err == nil {
			return true
		}
	}
	return false
}
