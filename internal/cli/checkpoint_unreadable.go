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
	"reflect"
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
	// checkpointReadUnreadable: asking again straight away gets the same
	// answer, so unattended passes wait (see unreadableCheckpoints.skippable)
	// or a person intervenes. That covers what Entire could not find or
	// decode, and, from a CLI that reports codes, a fetch that failed or was
	// refused the key. None of it is treated as permanent: older CLIs also
	// answer "checkpoint not found" when their fetch fails.
	checkpointReadUnreadable checkpointReadFailureClass = "unreadable"
	// checkpointReadAuthDenied is a denial recognised only from stderr, from a
	// CLI that reports no code. It keeps the backoff, as it always has. Every
	// further read in the pass would raise the same prompt, so the pass stops
	// at the first one.
	checkpointReadAuthDenied checkpointReadFailureClass = "auth_denied"
	// checkpointReadTransient is everything else, including what is not
	// recognised: today's backoff is the safe default for an unknown cause.
	checkpointReadTransient checkpointReadFailureClass = "transient"
)

// Error codes `checkpoint explain --json` prints on stdout when a read fails,
// from CLIs that report them. "error" says nothing specific, so it falls back
// to the stderr markers like a CLI that prints no code.
const (
	checkpointErrorNotFound        = "checkpoint_not_found"
	checkpointErrorFetchFailed     = "fetch_failed"
	checkpointErrorAuthDenied      = "auth_denied"
	checkpointErrorMetadataInvalid = "metadata_invalid"
)

// checkpointExplainError is a failed `checkpoint explain` with the code the
// host reported, so classification does not depend on its wording.
type checkpointExplainError struct {
	Code string
	err  error
}

func (e *checkpointExplainError) Error() string { return e.err.Error() }
func (e *checkpointExplainError) Unwrap() error { return e.err }

// checkpointExplainErrorCode reads the error document a failed
// `checkpoint explain --json` prints on stdout. Older CLIs print nothing,
// and a partial success prints the normal envelope, which has no "error".
func checkpointExplainErrorCode(stdout []byte) string {
	var envelope struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(stdout, &envelope) != nil || envelope.Error == nil {
		return ""
	}
	return envelope.Error.Code
}

func hostErrorCode(err error) string {
	var explainErr *checkpointExplainError
	if !errors.As(err, &explainErr) {
		return ""
	}
	switch explainErr.Code {
	case checkpointErrorNotFound, checkpointErrorFetchFailed, checkpointErrorAuthDenied, checkpointErrorMetadataInvalid:
		return explainErr.Code
	}
	return ""
}

// Matched on the host CLI's stderr, which runExecCommand folds into the error,
// when the host reported no specific code.
//
// On those CLIs "checkpoint not found" does not distinguish absence from a
// failed fetch: `explain --json` logs a failed checkpoint ref or metadata
// branch fetch at debug level and reports no match. An auth denial on that
// path therefore arrives as "not found", and only the markers below that the
// host does print can be told apart.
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
	}
)

func classifyCheckpointReadFailure(err error) checkpointReadFailureClass {
	if err == nil || errors.Is(err, errCheckpointDetailBreakerOpen) {
		return checkpointReadTransient
	}
	if hostErrorCode(err) != "" {
		return checkpointReadUnreadable
	}
	if textAuthDenied(err) {
		return checkpointReadAuthDenied
	}
	if unreadableReason(err) != "" {
		return checkpointReadUnreadable
	}
	return checkpointReadTransient
}

func textAuthDenied(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, marker := range checkpointAuthDeniedMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// checkpointReadRefusedCredentials reports a read that was refused the key,
// coded or not: every further read in the pass would prompt again.
func checkpointReadRefusedCredentials(err error) bool {
	if err == nil || errors.Is(err, errCheckpointDetailBreakerOpen) {
		return false
	}
	if code := hostErrorCode(err); code != "" {
		return code == checkpointErrorAuthDenied
	}
	return textAuthDenied(err)
}

// checkpointReadFailure is one checkpoint a routed selection pass could not
// read, with the cause kept for the classification and the notice.
type checkpointReadFailure struct {
	CheckpointID string
	Class        checkpointReadFailureClass
	Err          error
	// Reason is what the record and status show for an unreadable failure.
	Reason string
}

// errCheckpointsUnreadable marks an export in which every checkpoint that had
// to be asked about was unreadable and nothing else was available. It is not
// durable: a failed fetch can look like this, and the backoff's retries skip
// the recorded checkpoints, so they cost no connection.
var errCheckpointsUnreadable = errors.New("checkpoint_unreadable")

// unreadableCheckpointsPath records checkpoints Entire answered for but could
// not read, so unattended passes stop asking about them.
const unreadableCheckpointsPath = "export/unreadable-checkpoints.json"

const unreadableCheckpointsVersion = 1

// A recorded checkpoint is not asked about again before a wait has passed:
// unreadableRetryWaitMin after the first unreadable answer, doubling with
// each further one in a row up to unreadableRetryWaitMax.
const (
	unreadableRetryWaitMin = time.Hour
	unreadableRetryWaitMax = 24 * time.Hour
)

// unreadableRetryWait is the wait after that many unreadable answers in a row.
func unreadableRetryWait(attempts int) time.Duration {
	wait := unreadableRetryWaitMin
	for i := 1; i < attempts && wait < unreadableRetryWaitMax; i++ {
		wait *= 2
	}
	return min(wait, unreadableRetryWaitMax)
}

type unreadableCheckpoints struct {
	Version int `json:"version"`
	// Fingerprint is the checkpoint refs as they stood at the last save. It
	// stands in for the fingerprint of a record written before records kept
	// their own.
	Fingerprint string                                `json:"fingerprint"`
	Checkpoints map[string]unreadableCheckpointRecord `json:"checkpoints"`
}

type unreadableCheckpointRecord struct {
	Reason    string    `json:"reason"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// Sessions are the identities the brain had published from this
	// checkpoint. Every export lists them as unavailable, so their facts are
	// not treated as deleted while the checkpoint cannot be read.
	Sessions []bmanifest.UnavailableSession `json:"sessions,omitempty"`
	// Retry marks a record whose checkpoint the last pass asked about without
	// getting "unreadable" back (it read, or the read failed for a reason
	// that clears), or one made for sessions published as unavailable while
	// their checkpoint still read. No pass skips it and status does not count
	// it. It keeps its sessions tied to the checkpoint, and every export lists
	// the ones it does not serve as unavailable, until the published manifest
	// serves all of them; it is removed then.
	Retry bool `json:"retry,omitempty"`
	// Attempts counts the unreadable answers in a row, which sets the wait.
	Attempts int `json:"attempts,omitempty"`
	// NotBefore is when the wait ends. Unattended passes do not ask before
	// it, even when the refs moved: every new checkpoint moves them.
	NotBefore time.Time `json:"not_before,omitzero"`
	// Fingerprint is the checkpoint refs as they stood when this checkpoint
	// was last asked about. While it is unchanged nothing new can have
	// arrived for the checkpoint.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// retriesOnTimeAlone says the answer can change without new checkpoint data:
// a fetch that failed or was refused the key leaves it open whether the
// checkpoint exists, and the network or the key comes back without a ref
// moving. A record written before records kept a wait has no time to retry
// at, and keeps waiting for the refs to move until it is asked about again.
func (r unreadableCheckpointRecord) retriesOnTimeAlone() bool {
	return r.Attempts > 0 && (r.Reason == checkpointErrorFetchFailed || r.Reason == checkpointErrorAuthDenied)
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
	// A record written before records kept their own refs was asked about
	// under the ledger's. It counts no attempts; one that does and has no
	// refs was asked about while they could not be read, and stays that way.
	// Where the ledger's refs could not be read either, the record is marked
	// to ask again, or the refs of a later save would pass for its own.
	for id, record := range ledger.Checkpoints {
		if record.Fingerprint == "" && record.Attempts == 0 {
			record.Fingerprint = ledger.Fingerprint
			record.Retry = record.Retry || ledger.Fingerprint == ""
			ledger.Checkpoints[id] = record
		}
	}
	return ledger
}

// skippable returns the recorded checkpoints an unattended pass may leave
// unasked: those last answered "unreadable" whose wait has not passed, and
// after it those only new checkpoint data can change, while the refs stand
// as they did when the checkpoint was last asked about. A fingerprint that
// could not be read counts as moved.
func (l unreadableCheckpoints) skippable(fingerprint string, now time.Time) map[string]unreadableCheckpointRecord {
	out := l.answered()
	for id, record := range out {
		if now.Before(record.NotBefore) {
			continue
		}
		if record.retriesOnTimeAlone() || fingerprint == "" || record.Fingerprint != fingerprint {
			delete(out, id)
		}
	}
	return out
}

// answered is the records whose checkpoint last answered "unreadable".
func (l unreadableCheckpoints) answered() map[string]unreadableCheckpointRecord {
	out := make(map[string]unreadableCheckpointRecord, len(l.Checkpoints))
	for id, record := range l.Checkpoints {
		if !record.Retry {
			out[id] = record
		}
	}
	return out
}

// nextUnreadableCheckpoints is the record after a pass, before the export
// knows whether it will publish: what it found unreadable, plus what it
// deliberately left unasked. A recorded checkpoint the pass asked about and
// got any other outcome for (it read, or failed for a reason that clears)
// stays as a Retry record, so its sessions are not forgotten if the export
// then refuses. A recorded checkpoint the pass did not ask about and did not
// skip is no longer listed, and leaves, but only when the list was the whole
// catalog: a branch-scoped or limited list leaves out checkpoints that still
// exist. published names the sessions the brain serves from each checkpoint.
func nextUnreadableCheckpoints(previous unreadableCheckpoints, fingerprint string, asked []checkpointListEntry, failures []checkpointReadFailure, skipped map[string]unreadableCheckpointRecord, published map[string][]bmanifest.UnavailableSession, completeInventory bool, now time.Time) unreadableCheckpoints {
	next := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Fingerprint: fingerprint, Checkpoints: map[string]unreadableCheckpointRecord{}}
	for id, record := range skipped {
		// Another export may have asked since this one chose to skip it. Its
		// answer stands over the stale copy: an unreadable one sets the wait,
		// and any other must not become skippable again.
		sessions := record.Sessions
		if latest, known := previous.Checkpoints[id]; known {
			record = latest
		}
		record.Sessions = mergeUnavailableSessions(sessions, previous.Checkpoints[id].Sessions)
		next.Checkpoints[id] = record
	}
	for _, checkpoint := range asked {
		if prior, known := previous.Checkpoints[checkpoint.CheckpointID]; known {
			// LastSeen is this pass's time, so a merge can order the mark
			// against an unreadable answer another export saved.
			prior.Retry, prior.LastSeen = true, now
			prior.Attempts, prior.NotBefore = 0, time.Time{}
			next.Checkpoints[checkpoint.CheckpointID] = prior
		}
	}
	for _, failure := range failures {
		prior, known := previous.Checkpoints[failure.CheckpointID]
		if failure.Class != checkpointReadUnreadable {
			continue
		}
		record := unreadableCheckpointRecord{Reason: failure.Reason, FirstSeen: now, LastSeen: now, Attempts: 1, Fingerprint: fingerprint}
		if known && !prior.FirstSeen.IsZero() {
			record.FirstSeen = prior.FirstSeen
		}
		if known && !prior.Retry {
			record.Attempts = prior.Attempts + 1
		}
		record.NotBefore = now.Add(unreadableRetryWait(record.Attempts))
		record.Sessions = mergeUnavailableSessions(prior.Sessions, published[failure.CheckpointID])
		next.Checkpoints[failure.CheckpointID] = record
	}
	if !completeInventory {
		for id, record := range previous.Checkpoints {
			if _, kept := next.Checkpoints[id]; !kept {
				next.Checkpoints[id] = record
			}
		}
	}
	return next
}

// mergeUnreadableLedgers is every record in either, with the sessions of a
// checkpoint both hold combined and the rest from the record with the later
// LastSeen: its answer and wait, or its mark to ask again. Records with the
// same LastSeen keep the mark: asking again is the safe side.
func mergeUnreadableLedgers(base, other unreadableCheckpoints) unreadableCheckpoints {
	merged := base
	merged.Checkpoints = make(map[string]unreadableCheckpointRecord, len(base.Checkpoints)+len(other.Checkpoints))
	for id, record := range base.Checkpoints {
		merged.Checkpoints[id] = record
	}
	for id, record := range other.Checkpoints {
		mine, known := merged.Checkpoints[id]
		if !known {
			merged.Checkpoints[id] = record
			continue
		}
		sessions := mergeUnavailableSessions(mine.Sessions, record.Sessions)
		firstSeen := mine.FirstSeen
		if !record.FirstSeen.IsZero() && (firstSeen.IsZero() || record.FirstSeen.Before(firstSeen)) {
			firstSeen = record.FirstSeen
		}
		if record.LastSeen.After(mine.LastSeen) || (record.LastSeen.Equal(mine.LastSeen) && record.Retry) {
			mine = record
		}
		mine.Sessions, mine.FirstSeen = sessions, firstSeen
		merged.Checkpoints[id] = mine
	}
	return merged
}

// mergeUnavailableSessions is the union of both lists, first-seen order.
func mergeUnavailableSessions(lists ...[]bmanifest.UnavailableSession) []bmanifest.UnavailableSession {
	var out []bmanifest.UnavailableSession
	seen := map[bmanifest.UnavailableSession]bool{}
	for _, list := range lists {
		for _, session := range list {
			if !seen[session] {
				seen[session] = true
				out = append(out, session)
			}
		}
	}
	return out
}

// recordTranscriptUnavailableLocked ties sessions published as unavailable
// for want of transcripts to their checkpoints, as retry records, so a later
// unreadable read of that checkpoint still finds them. fresh starts the record
// over instead of adding to it. Needs the brain write lock held.
func recordTranscriptUnavailableLocked(brainDir string, byCheckpoint map[string][]bmanifest.UnavailableSession, fresh bool, now time.Time) error {
	ledger := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{}}
	if !fresh {
		ledger = loadUnreadableCheckpoints(brainDir)
	}
	changed := fresh
	for id, sessions := range byCheckpoint {
		if id == "" {
			continue
		}
		record, known := ledger.Checkpoints[id]
		if !known {
			record = unreadableCheckpointRecord{FirstSeen: now, LastSeen: now, Retry: true}
		}
		merged := mergeUnavailableSessions(record.Sessions, sessions)
		if known && len(merged) == len(record.Sessions) {
			continue
		}
		record.Sessions = merged
		ledger.Checkpoints[id] = record
		changed = true
	}
	if !changed {
		return nil
	}
	return saveUnreadableCheckpointsLocked(brainDir, ledger)
}

// servedSessions is every session the published brain serves.
func servedSessions(brainDir string) map[bmanifest.UnavailableSession]bool {
	served := map[bmanifest.UnavailableSession]bool{}
	for _, sessions := range publishedSessionsByCheckpoint(brainDir) {
		for _, session := range sessions {
			served[session] = true
		}
	}
	return served
}

// publishedSessionsByCheckpoint is what the published brain serves from each
// checkpoint, keyed by the checkpoint it was last read from.
func publishedSessionsByCheckpoint(brainDir string) map[string][]bmanifest.UnavailableSession {
	manifest, err := bmanifest.Load(brainDir)
	if err != nil || manifest == nil {
		return nil
	}
	out := map[string][]bmanifest.UnavailableSession{}
	for _, session := range manifest.Sessions {
		out[session.LatestCheckpoint] = append(out[session.LatestCheckpoint], bmanifest.UnavailableSession{SessionID: session.SessionID, Branch: session.Branch})
	}
	return out
}

// unreadableReason is the cause as a person would search for it: the host's
// code, or the marker that classified the failure, not the whole folded
// command line.
func unreadableReason(err error) string {
	if err == nil {
		return ""
	}
	if code := hostErrorCode(err); code != "" {
		return code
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
	return brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		return saveUnreadableCheckpointsLocked(brainDir, ledger)
	})
}

// saveUnreadableCheckpointsLocked needs the brain write lock held.
func saveUnreadableCheckpointsLocked(brainDir string, ledger unreadableCheckpoints) error {
	path := unreadableCheckpointsFile(brainDir)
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
}

// checkpointRefsFingerprintArgs lists every ref a checkpoint's bytes can
// arrive through: the aggregate branch, its fetched copy under each remote
// checkpoint reads consult (the elected sync remote need not be origin), and
// the per-checkpoint refs the git-refs store fetches one at a time. The
// remote election reads local config only.
func checkpointRefsFingerprintArgs(ctx context.Context, runner CommandRunner, repoDir string) []string {
	args := []string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/entire/checkpoints/"}
	for _, remote := range checkpointReadRemotes(ctx, runner, repoDir, true) {
		args = append(args, "refs/remotes/"+remote+"/entire/checkpoints/")
	}
	return append(args, checkpointRefPrefix)
}

// checkpointRefsFingerprint returns "" when the refs cannot be read, which
// makes every recorded checkpoint eligible to be asked again.
func checkpointRefsFingerprint(ctx context.Context, runner CommandRunner, repoDir string) string {
	out, _, err := runner.Run(ctx, repoDir, "git", checkpointRefsFingerprintArgs(ctx, runner, repoDir)...)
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
	now         time.Time
}

type brainStatusUnreadableCheckpoint struct {
	ID        string    `json:"id"`
	Reason    string    `json:"reason,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
	// NotBefore is the earliest an unattended pass asks about it again.
	NotBefore time.Time `json:"not_before,omitzero"`
}

func statusUnreadableCheckpoints(brainDir string, now time.Time) *brainStatusUnreadableCheckpoints {
	ledger := loadUnreadableCheckpoints(brainDir)
	answered := ledger.answered()
	if len(answered) == 0 {
		return nil
	}
	out := &brainStatusUnreadableCheckpoints{Count: len(answered), now: now}
	for id, record := range answered {
		out.Checkpoints = append(out.Checkpoints, brainStatusUnreadableCheckpoint{ID: id, Reason: record.Reason, FirstSeen: record.FirstSeen, NotBefore: record.NotBefore})
	}
	sort.Slice(out.Checkpoints, func(i, j int) bool { return out.Checkpoints[i].ID < out.Checkpoints[j].ID })
	return out
}

// notice is the one line status prints. IDs are listed in full so they can be
// pasted into `checkpoint explain`; past a few they are counted instead.
// "Could not read" rather than "missing": an older host's "not found" also
// covers a fetch that failed, and a coded fetch failure is no proof either way.
func (u *brainStatusUnreadableCheckpoints) notice() string {
	if u == nil || u.Count == 0 || len(u.Checkpoints) == 0 {
		return ""
	}
	const shown = 3
	ids := make([]string, 0, shown+1)
	reasons := map[string]bool{}
	// While every wait is still running, no unattended pass asks before the
	// earliest of them ends.
	waitEnds := u.Checkpoints[0].NotBefore
	for i, checkpoint := range u.Checkpoints {
		if i < shown {
			ids = append(ids, checkpoint.ID)
		}
		if checkpoint.NotBefore.Before(waitEnds) {
			waitEnds = checkpoint.NotBefore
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
	line := fmt.Sprintf("%d %s Entire could not read, ", u.Count, plural(u.Count, "checkpoint"))
	if waitEnds.After(u.now) {
		line += "not asked again before " + waitEnds.UTC().Format(time.RFC3339)
	} else {
		line += "may be asked about again on the next pass"
	}
	if len(reasonList) > 0 {
		line += " (" + strings.Join(reasonList, ", ") + ")"
	}
	return line + ": " + strings.Join(ids, ", ")
}

func (u *brainStatusUnreadableCheckpoints) remedy(brainCmd string) string {
	if u == nil || len(u.Checkpoints) == 0 {
		return ""
	}
	var notFound, unreachable bool
	for _, checkpoint := range u.Checkpoints {
		switch checkpoint.Reason {
		case "checkpoint not found":
			notFound = true
		case checkpointErrorFetchFailed, checkpointErrorAuthDenied:
			unreachable = true
		}
	}
	line := "see why with `" + entireBinaryName + " checkpoint explain " + u.Checkpoints[0].ID + "`"
	if notFound {
		line += "; \"not found\" can also mean the fetch failed (credentials, network or the wrong remote)"
	}
	if unreachable {
		line += "; " + checkpointErrorFetchFailed + " and " + checkpointErrorAuthDenied + " mean the checkpoint remote could not be read (network, SSH key or remote settings)"
	}
	return line + "; once fixed, run `" + brainCmd + " refresh` to retry"
}

// unreadableCheckpointState is one export's view of the record: what it may
// leave unasked, and where to write what it learns.
type unreadableCheckpointState struct {
	brainDir    string
	fingerprint string
	previous    unreadableCheckpoints
	skipped     map[string]unreadableCheckpointRecord
	// completeInventory says the export lists the whole catalog, so a
	// recorded checkpoint missing from its list is gone.
	completeInventory bool
	// recorded is the record as this pass saved it.
	recorded unreadableCheckpoints
}

// loadUnreadableCheckpointState reads the fingerprint even when nothing may be
// skipped, so a manual refresh records its findings against the current refs.
func loadUnreadableCheckpointState(ctx context.Context, runner CommandRunner, repoDir, brainDir string, skipKnown, completeInventory bool, now time.Time) *unreadableCheckpointState {
	state := &unreadableCheckpointState{
		brainDir:          brainDir,
		fingerprint:       checkpointRefsFingerprint(ctx, runner, repoDir),
		previous:          loadUnreadableCheckpoints(brainDir),
		completeInventory: completeInventory,
	}
	if skipKnown {
		state.skipped = state.previous.skippable(state.fingerprint, now)
	}
	return state
}

// withoutSkipped also narrows the skipped set to what Entire still lists: a
// checkpoint it no longer lists is nothing this export goes without.
func (s *unreadableCheckpointState) withoutSkipped(checkpoints []checkpointListEntry) []checkpointListEntry {
	if s == nil || len(s.skipped) == 0 {
		return checkpoints
	}
	listed := make(map[string]unreadableCheckpointRecord, len(s.skipped))
	kept := make([]checkpointListEntry, 0, len(checkpoints))
	for _, checkpoint := range checkpoints {
		if record, skip := s.skipped[checkpoint.CheckpointID]; skip {
			listed[checkpoint.CheckpointID] = record
			continue
		}
		kept = append(kept, checkpoint)
	}
	s.skipped = listed
	return kept
}

// save records what the pass learned before the export decides whether to
// publish; commit finishes the record once it has.
//
// Another export may have saved since this one loaded the record, and may
// already have published the sessions it recorded as unavailable, so the
// manifest no longer names them. The record is read again under the write
// lock and merged, never replaced from the earlier read.
func (s *unreadableCheckpointState) save(ctx context.Context, asked []checkpointListEntry, failures []checkpointReadFailure, now time.Time) error {
	if s == nil {
		return nil
	}
	return brainstore.WithBrainWriteLockContext(ctx, s.brainDir, func() error {
		current := loadUnreadableCheckpoints(s.brainDir)
		previous := mergeUnreadableLedgers(s.previous, current)
		var published map[string][]bmanifest.UnavailableSession
		for _, failure := range failures {
			if failure.Class == checkpointReadUnreadable {
				published = publishedSessionsByCheckpoint(s.brainDir)
				break
			}
		}
		s.recorded = nextUnreadableCheckpoints(previous, s.fingerprint, asked, failures, s.skipped, published, s.completeInventory, now)
		// This export's list says nothing about a record another export
		// added or changed after this one loaded the record: the checkpoint
		// may have appeared after the list was made.
		for id, record := range current.Checkpoints {
			if _, kept := s.recorded.Checkpoints[id]; kept {
				continue
			}
			if loaded, known := s.previous.Checkpoints[id]; known && reflect.DeepEqual(loaded, record) {
				continue
			}
			s.recorded.Checkpoints[id] = record
		}
		if len(s.recorded.Checkpoints) == 0 && len(current.Checkpoints) == 0 {
			return nil
		}
		return saveUnreadableCheckpointsLocked(s.brainDir, s.recorded)
	})
}

// commit runs once the export has published. Retry records exist to outlive
// a refusal, and to keep the sessions of a checkpoint that reads again until
// the brain serves them.
func (s *unreadableCheckpointState) commit(ctx context.Context) error {
	if s == nil {
		return nil
	}
	answered := s.recorded.answered()
	if len(answered) == len(s.recorded.Checkpoints) {
		return nil
	}
	retries := s.recorded.Checkpoints
	s.recorded.Checkpoints = answered
	// Only this pass's retry records go, only while the record on disk still
	// marks them as retries, and only once the new manifest serves every
	// session that record holds: a checkpoint whose metadata reads again can
	// still lack transcripts, and the record is then the only thing tying its
	// sessions to it.
	return brainstore.WithBrainWriteLockContext(ctx, s.brainDir, func() error {
		current := loadUnreadableCheckpoints(s.brainDir)
		served := servedSessions(s.brainDir)
		changed := false
		for id, record := range retries {
			latest, ok := current.Checkpoints[id]
			if !record.Retry || !ok || !latest.Retry {
				continue
			}
			stillUnserved := false
			for _, session := range latest.Sessions {
				stillUnserved = stillUnserved || !served[session]
			}
			if stillUnserved {
				continue
			}
			delete(current.Checkpoints, id)
			changed = true
		}
		if !changed {
			return nil
		}
		return saveUnreadableCheckpointsLocked(s.brainDir, current)
	})
}

// ids lists every checkpoint this export goes without: the ones it found
// unreadable and the ones it left unasked.
func (s *unreadableCheckpointState) ids() []string {
	if s == nil {
		return nil
	}
	answered := s.recorded.answered()
	ids := make([]string, 0, len(answered))
	for id := range answered {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// skippedSessions are the published sessions the checkpoints in ids() held.
func (s *unreadableCheckpointState) skippedSessions() []bmanifest.UnavailableSession {
	return s.sessionsOf(s.ids())
}

// unavailableSessions are the published sessions every record holds, retry
// records included: a checkpoint that reads again can name fewer sessions
// than the brain published from it. They go straight into the manifest's
// unavailable list, minus the ones the export serves, instead of back through
// selection, so they need no transcript bytes and come out the same on every
// export and in every clone, partial or not.
func (s *unreadableCheckpointState) unavailableSessions() []bmanifest.UnavailableSession {
	if s == nil {
		return nil
	}
	ids := make([]string, 0, len(s.recorded.Checkpoints))
	for id := range s.recorded.Checkpoints {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return s.sessionsOf(ids)
}

func (s *unreadableCheckpointState) sessionsOf(ids []string) []bmanifest.UnavailableSession {
	if s == nil {
		return nil
	}
	lists := make([][]bmanifest.UnavailableSession, 0, len(ids))
	for _, id := range ids {
		lists = append(lists, s.recorded.Checkpoints[id].Sessions)
	}
	return mergeUnavailableSessions(lists...)
}
