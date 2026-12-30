package cli

import (
	"context"
	"strings"
	"time"

	"github.com/entireio/entire-brain/factmerge"
)

// anchorContainment decides which records the hosted push may publish: a
// record whose anchors cite a commit the remote does not have would become an
// orphan on the server (COR-2435; the reconciler burns its replication grace
// on it and records anchor_object_missing). A commit qualifies when it is
// reachable from an origin remote-tracking ref. A pre-push hook only
// reports intent. Git updates the tracking refs after remote acceptance.
//
// Fail closed: a commit this clone cannot positively confirm as pushed holds
// its record. A commit missing locally may be hosted already (a teammate's
// fact pulled down), and then holding it loses nothing — the server has it.
type anchorContainment struct {
	runner   CommandRunner
	repoDir  string
	verdicts map[string]bool
}

func newAnchorContainment(runner CommandRunner, repoDir string) *anchorContainment {
	return &anchorContainment{runner: runner, repoDir: repoDir, verdicts: map[string]bool{}}
}

// waitForOriginTips runs in the detached worker. Poll one local ref listing
// per attempt, regardless of the number of branches in the push. After a
// timeout, partial push or Git error, check each record normally. Only the
// origin containment check below can qualify a commit for upload.
func waitForOriginTips(ctx context.Context, runner CommandRunner, repoDir string, tips []string) {
	pending := make(map[string]bool)
	for _, tip := range tips {
		if verifyCommitIDPattern.MatchString(tip) {
			pending[strings.ToLower(tip)] = true
		}
	}
	if len(pending) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for delay := 100 * time.Millisecond; ctx.Err() == nil; delay = min(2*delay, 2*time.Second) {
		out, _, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, true, "for-each-ref", "--format=%(objectname)", "refs/remotes/origin")
		if err != nil {
			return
		}
		for _, sha := range strings.Fields(string(out)) {
			delete(pending, sha)
		}
		if len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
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
	// A commit reachable only from a fork cannot qualify.
	stdout, _, err := runCheckpointGitWithPolicy(ctx, c.runner, c.repoDir, true, "for-each-ref", "--format=%(refname)", "--contains", commit, "refs/remotes/origin")
	return err == nil && strings.TrimSpace(string(stdout)) != ""
}
