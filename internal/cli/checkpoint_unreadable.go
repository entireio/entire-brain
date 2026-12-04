package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// checkpointReadFailureClass says what can make a failed `checkpoint explain`
// succeed later, which decides whether retrying on a timer is worth anything.
type checkpointReadFailureClass string

const (
	// checkpointReadUnreadable: Entire answered, and the answer was that the
	// checkpoint's bytes are absent or corrupt. Only new checkpoint data or a
	// person changes that, so unattended passes wait for one of those.
	checkpointReadUnreadable checkpointReadFailureClass = "unreadable"
	// checkpointReadAuthDenied clears without new data (the agent unlocks,
	// the key comes back), so it keeps the backoff. Every further read in the
	// pass would raise the same prompt, so the pass stops at the first one.
	checkpointReadAuthDenied checkpointReadFailureClass = "auth_denied"
	// checkpointReadTransient is everything else, including what is not
	// recognised: today's backoff is the safe default for an unknown cause.
	checkpointReadTransient checkpointReadFailureClass = "transient"
)

// Matched on the host CLI's stderr, which runExecCommand folds into the error;
// the host has no structured error channel for `checkpoint explain`.
//
// "checkpoint not found" is reported only on positive evidence of absence:
// the host surfaces transport failures as errors of their own rather than as
// absence (cli: checkpoint/remote/checkpoint_ref.go, FetchCheckpointRef).
var (
	checkpointUnreadableMarkers = []string{
		"checkpoint not found",
		"failed to parse metadata.json",
		"failed to parse session metadata",
	}
	checkpointAuthDeniedMarkers = []string{
		"permission denied (publickey",
		"agent refused operation",
		"could not read username",
		"could not read password",
		"authentication failed",
		"host key verification failed",
	}
)

func classifyCheckpointReadFailure(err error) checkpointReadFailureClass {
	if err == nil || errors.Is(err, errCheckpointDetailBreakerOpen) {
		return checkpointReadTransient
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range checkpointAuthDeniedMarkers {
		if strings.Contains(msg, marker) {
			return checkpointReadAuthDenied
		}
	}
	for _, marker := range checkpointUnreadableMarkers {
		if strings.Contains(msg, marker) {
			return checkpointReadUnreadable
		}
	}
	return checkpointReadTransient
}

// checkpointReadFailure is one checkpoint a routed selection pass could not
// read, with the cause kept for the classification and the notice.
type checkpointReadFailure struct {
	CheckpointID string
	Class        checkpointReadFailureClass
	Err          error
}

// errCheckpointsUnreadable marks an export in which every checkpoint that had
// to be asked about was unreadable and nothing else was available. No retry
// changes that, so the memory worker treats it as durable.
var errCheckpointsUnreadable = errors.New("checkpoint_unreadable")

// unreadableCheckpointsPath records checkpoints Entire answered for but could
// not read, so unattended passes stop asking about them.
const unreadableCheckpointsPath = "export/unreadable-checkpoints.json"

const unreadableCheckpointsVersion = 1

type unreadableCheckpoints struct {
	Version int `json:"version"`
	// Fingerprint is the checkpoint refs as they stood when these reads
	// failed. While it is unchanged nothing new can have arrived for them.
	Fingerprint string                                `json:"fingerprint"`
	Checkpoints map[string]unreadableCheckpointRecord `json:"checkpoints"`
}

type unreadableCheckpointRecord struct {
	Reason    string    `json:"reason"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

func unreadableCheckpointsFile(brainDir string) string {
	return filepath.Join(brainDir, filepath.FromSlash(unreadableCheckpointsPath))
}

func loadUnreadableCheckpoints(brainDir string) unreadableCheckpoints {
	empty := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{}}
	data, err := os.ReadFile(unreadableCheckpointsFile(brainDir))
	if err != nil {
		return empty
	}
	var ledger unreadableCheckpoints
	if err := json.Unmarshal(data, &ledger); err != nil || ledger.Version != unreadableCheckpointsVersion || ledger.Checkpoints == nil {
		return empty
	}
	return ledger
}

// skippable returns the recorded checkpoints an unattended pass may leave
// unasked: all of them while the refs are unchanged, none once they move or
// when the fingerprint could not be read.
func (l unreadableCheckpoints) skippable(fingerprint string) map[string]unreadableCheckpointRecord {
	if fingerprint == "" || l.Fingerprint != fingerprint {
		return nil
	}
	return l.Checkpoints
}

// nextUnreadableCheckpoints is the record after a pass: what it found
// unreadable, plus what it deliberately left unasked. A checkpoint that read
// this time is gone from it.
func nextUnreadableCheckpoints(previous unreadableCheckpoints, fingerprint string, failures []checkpointReadFailure, skipped map[string]unreadableCheckpointRecord, now time.Time) unreadableCheckpoints {
	next := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: fingerprint, Checkpoints: map[string]unreadableCheckpointRecord{}}
	for id, record := range skipped {
		next.Checkpoints[id] = record
	}
	for _, failure := range failures {
		if failure.Class != checkpointReadUnreadable {
			continue
		}
		record := unreadableCheckpointRecord{Reason: unreadableReason(failure.Err), FirstSeen: now, LastSeen: now}
		if prior, ok := previous.Checkpoints[failure.CheckpointID]; ok && !prior.FirstSeen.IsZero() {
			record.FirstSeen = prior.FirstSeen
		}
		next.Checkpoints[failure.CheckpointID] = record
	}
	return next
}

// unreadableReason is the cause as a person would search for it: the marker
// that classified the failure, not the whole folded command line.
func unreadableReason(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range checkpointUnreadableMarkers {
		if strings.Contains(msg, marker) {
			return marker
		}
	}
	return ""
}

func saveUnreadableCheckpoints(ctx context.Context, brainDir string, ledger unreadableCheckpoints) error {
	path := unreadableCheckpointsFile(brainDir)
	return brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		if len(ledger.Checkpoints) == 0 {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		data, err := json.MarshalIndent(ledger, "", "  ")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return brainstore.WriteFileAtomic(path, append(data, '\n'), 0o600)
	})
}

// checkpointRefsFingerprintArgs lists every ref a checkpoint's bytes can
// arrive through: the aggregate branch, its fetched copy, and the
// per-checkpoint refs the git-refs store fetches one at a time.
func checkpointRefsFingerprintArgs() []string {
	return []string{"for-each-ref", "--format=%(refname) %(objectname)",
		"refs/heads/entire/checkpoints/", "refs/remotes/origin/entire/checkpoints/", checkpointRefPrefix}
}

// checkpointRefsFingerprint returns "" when the refs cannot be read, which
// makes every recorded checkpoint eligible to be asked again.
func checkpointRefsFingerprint(ctx context.Context, runner CommandRunner, repoDir string) string {
	out, _, err := runner.Run(ctx, repoDir, "git", checkpointRefsFingerprintArgs()...)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:])
}

// brainStatusUnreadableCheckpoints is status's view of the record: the
// checkpoints unattended passes have stopped asking about, and why.
type brainStatusUnreadableCheckpoints struct {
	Count       int                               `json:"count"`
	Checkpoints []brainStatusUnreadableCheckpoint `json:"checkpoints"`
}

type brainStatusUnreadableCheckpoint struct {
	ID        string    `json:"id"`
	Reason    string    `json:"reason,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
}

func statusUnreadableCheckpoints(brainDir string) *brainStatusUnreadableCheckpoints {
	ledger := loadUnreadableCheckpoints(brainDir)
	if len(ledger.Checkpoints) == 0 {
		return nil
	}
	out := &brainStatusUnreadableCheckpoints{Count: len(ledger.Checkpoints)}
	for id, record := range ledger.Checkpoints {
		out.Checkpoints = append(out.Checkpoints, brainStatusUnreadableCheckpoint{ID: id, Reason: record.Reason, FirstSeen: record.FirstSeen})
	}
	sort.Slice(out.Checkpoints, func(i, j int) bool { return out.Checkpoints[i].ID < out.Checkpoints[j].ID })
	return out
}

// notice is the one line status prints. IDs are listed in full so they can be
// pasted into `checkpoint explain`; past a few they are counted instead.
func (u *brainStatusUnreadableCheckpoints) notice() string {
	if u == nil || u.Count == 0 {
		return ""
	}
	const shown = 3
	ids := make([]string, 0, shown+1)
	reasons := map[string]bool{}
	for i, checkpoint := range u.Checkpoints {
		if i < shown {
			ids = append(ids, checkpoint.ID)
		}
		if checkpoint.Reason != "" {
			reasons[checkpoint.Reason] = true
		}
	}
	if len(u.Checkpoints) > shown {
		ids = append(ids, fmt.Sprintf("+%d more", len(u.Checkpoints)-shown))
	}
	reasonList := make([]string, 0, len(reasons))
	for reason := range reasons {
		reasonList = append(reasonList, reason)
	}
	sort.Strings(reasonList)
	line := fmt.Sprintf("%d unreadable %s skipped", u.Count, plural(u.Count, "checkpoint"))
	if len(reasonList) > 0 {
		line += " (" + strings.Join(reasonList, ", ") + ")"
	}
	return line + ": " + strings.Join(ids, ", ")
}

func (u *brainStatusUnreadableCheckpoints) remedy(brainCmd string) string {
	if u == nil || len(u.Checkpoints) == 0 {
		return ""
	}
	return "see why with `" + entireBinaryName + " checkpoint explain " + u.Checkpoints[0].ID + "`; once fixed, run `" + brainCmd + " refresh` to retry"
}

// unreadableCheckpointState is one export's view of the record: what it may
// leave unasked, and where to write what it learns.
type unreadableCheckpointState struct {
	brainDir    string
	fingerprint string
	previous    unreadableCheckpoints
	skipped     map[string]unreadableCheckpointRecord
}

// loadUnreadableCheckpointState reads the fingerprint even when nothing may be
// skipped, so a manual refresh records its findings against the current refs.
func loadUnreadableCheckpointState(ctx context.Context, runner CommandRunner, repoDir, brainDir string, skipKnown bool) *unreadableCheckpointState {
	state := &unreadableCheckpointState{
		brainDir:    brainDir,
		fingerprint: checkpointRefsFingerprint(ctx, runner, repoDir),
		previous:    loadUnreadableCheckpoints(brainDir),
	}
	if skipKnown {
		state.skipped = state.previous.skippable(state.fingerprint)
	}
	return state
}

func (s *unreadableCheckpointState) withoutSkipped(checkpoints []checkpointListEntry) []checkpointListEntry {
	if s == nil || len(s.skipped) == 0 {
		return checkpoints
	}
	kept := make([]checkpointListEntry, 0, len(checkpoints))
	for _, checkpoint := range checkpoints {
		if _, skip := s.skipped[checkpoint.CheckpointID]; !skip {
			kept = append(kept, checkpoint)
		}
	}
	return kept
}

func (s *unreadableCheckpointState) save(ctx context.Context, failures []checkpointReadFailure, now time.Time) error {
	if s == nil {
		return nil
	}
	next := nextUnreadableCheckpoints(s.previous, s.fingerprint, failures, s.skipped, now)
	if len(next.Checkpoints) == 0 && len(s.previous.Checkpoints) == 0 {
		return nil
	}
	return saveUnreadableCheckpoints(ctx, s.brainDir, next)
}

// ids lists every checkpoint this export goes without for good reason: the
// ones it found unreadable and the ones it left unasked.
func (s *unreadableCheckpointState) ids(failures []checkpointReadFailure) []string {
	seen := map[string]bool{}
	for _, failure := range failures {
		if failure.Class == checkpointReadUnreadable {
			seen[failure.CheckpointID] = true
		}
	}
	if s != nil {
		for id := range s.skipped {
			seen[id] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// carryForward keeps what the published brain already holds from checkpoints
// that cannot be read now, so publishing the readable rest does not drop
// them. A newer readable copy of the same session still wins. Whether the
// transcript bytes are still here is decided later, by the same partition
// every session goes through.
func (s *unreadableCheckpointState) carryForward(selected map[string]selectedSession, ids []string) int {
	if s == nil {
		return 0
	}
	manifest, err := bmanifest.Load(s.brainDir)
	if err != nil || manifest == nil {
		return 0
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	carried := 0
	for _, session := range manifest.Sessions {
		if !wanted[session.LatestCheckpoint] {
			continue
		}
		candidate := selectedSession{
			CheckpointID:     session.LatestCheckpoint,
			SessionIndex:     session.SessionIndex,
			SessionID:        session.SessionID,
			Branch:           session.Branch,
			SourceBranch:     session.SourceBranch,
			Agent:            session.Agent,
			Model:            session.Model,
			Kind:             session.Kind,
			ReviewSkills:     session.ReviewSkills,
			CreatedAt:        session.CreatedAt,
			TurnID:           session.TurnID,
			IsTask:           session.IsTask,
			ToolUseID:        session.ToolUseID,
			FilesTouched:     session.FilesTouched,
			TokenUsage:       session.TokenUsage,
			Summary:          session.Summary,
			CheckpointsCount: session.CheckpointsCount,
		}
		key := selectedSessionKey(candidate.Branch, candidate.SessionID)
		if current, ok := selected[key]; ok && !shouldReplaceSession(current, candidate) {
			continue
		}
		selected[key] = candidate
		carried++
	}
	return carried
}
