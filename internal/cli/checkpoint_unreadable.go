package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// Classify failures before deciding whether to publish a partial export.
type checkpointReadFailureClass string

const (
	// Preserve the failed checkpoint and publish the readable subset.
	checkpointReadUnreadable checkpointReadFailureClass = "unreadable"
	// A legacy credential error stops the pass before a second prompt.
	checkpointReadAuthDenied checkpointReadFailureClass = "auth_denied"
	// Unknown failures must not replace the current inventory.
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
// durable because a failed fetch can look like this.
var errCheckpointsUnreadable = errors.New("checkpoint_unreadable")

const unreadableCheckpointsVersion = bmanifest.UnreadableCheckpointsVersion

type unreadableCheckpoints bmanifest.UnreadableCheckpoints
type unreadableCheckpointRecord = bmanifest.UnreadableCheckpointRecord

func unreadableCheckpointsFile(brainDir string) string {
	return filepath.Join(brainDir, filepath.FromSlash(bmanifest.UnreadableCheckpointsPath))
}

func loadUnreadableCheckpoints(brainDir string) unreadableCheckpoints {
	return unreadableCheckpoints(bmanifest.LoadUnreadableCheckpoints(brainDir))
}

func (l unreadableCheckpoints) empty() bool {
	return len(l.Checkpoints) == 0 && !l.NoLocalSessions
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

// nextUnreadableCheckpoints includes only listed checkpoints. A retry
// keeps the previous session identities until publication succeeds.
// The caller preserves unlisted records separately.
func nextUnreadableCheckpoints(previous unreadableCheckpoints, asked []checkpointListEntry, failures []checkpointReadFailure, published map[string][]bmanifest.UnavailableSession, now time.Time) unreadableCheckpoints {
	next := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{}}
	for _, checkpoint := range asked {
		if prior, known := previous.Checkpoints[checkpoint.CheckpointID]; known {
			prior.Retry = true
			next.Checkpoints[checkpoint.CheckpointID] = prior
		}
	}
	for _, failure := range failures {
		prior, known := previous.Checkpoints[failure.CheckpointID]
		if failure.Class != checkpointReadUnreadable {
			continue
		}
		record := unreadableCheckpointRecord{Reason: failure.Reason, FirstSeen: now, LastSeen: now}
		if known && !prior.FirstSeen.IsZero() {
			record.FirstSeen = prior.FirstSeen
		}
		record.Sessions = mergeUnavailableSessions(prior.Sessions, published[failure.CheckpointID])
		next.Checkpoints[failure.CheckpointID] = record
	}
	return next
}

// mergeUnreadableLedgers is every record in either, with the sessions of a
// checkpoint both hold combined. A record either marks as a retry stays one:
// asking again is the safe side.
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
		mine.Sessions = mergeUnavailableSessions(mine.Sessions, record.Sessions)
		mine.Retry = mine.Retry || record.Retry
		if !record.FirstSeen.IsZero() && (mine.FirstSeen.IsZero() || record.FirstSeen.Before(mine.FirstSeen)) {
			mine.FirstSeen = record.FirstSeen
		}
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

// A local scan can omit previously published checkpoints. Keep their
// session identities in the next manifest and in the failure record so a
// later branch-scoped export cannot accidentally authorize their upload.
func localUnavailableSessions(brainDir string, previous *exportManifest, sessions []exportSession, byCheckpoint map[string][]bmanifest.UnavailableSession) []bmanifest.UnavailableSession {
	ledger := unreadableCheckpointState{recorded: loadUnreadableCheckpoints(brainDir)}
	missing := append(ledger.unavailableSessions(), previous.UnavailableSessions...)
	served := servedSessionIDs(sessions)
	for _, session := range previous.Sessions {
		if served[session.SessionID] {
			continue
		}
		entry := bmanifest.UnavailableSession{SessionID: session.SessionID, Branch: session.Branch}
		id := session.LatestCheckpoint
		byCheckpoint[id] = append(byCheckpoint[id], entry)
		missing = append(missing, entry)
	}
	return missing
}

// holdLocalSessions keeps the last good index when no local transcript
// can be served. The index may omit sources from earlier branch exports,
// so enumerating its entries cannot identify every affected memory.
func holdLocalSessions(ctx context.Context, brainDir string) error {
	return brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		ledger := loadUnreadableCheckpoints(brainDir)
		if ledger.NoLocalSessions {
			return nil
		}
		ledger.NoLocalSessions = true
		ledger.RecoveredBy = nil
		return saveUnreadableCheckpointsLocked(brainDir, ledger)
	})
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

// Keep alternate sources separate from the retry decision for the failed
// checkpoint. A partial pass can confirm recovery but cannot disprove it
// merely by omitting a session.
func updateRecoveredSources(current *unreadableCheckpoints, served []exportSession, complete bool) bool {
	recovered := make(map[string]string)
	// Visibility follows the session ID across checkpoint and branch changes.
	// Only retain evidence for sessions affected by an outstanding failure.
	for _, record := range current.Checkpoints {
		for _, session := range record.Sessions {
			id := session.SessionID
			recovered[id] = ""
			if !complete {
				recovered[id] = current.RecoveredBy[id]
			}
		}
	}
	// A checkpoint with a pending retry for a sibling still counts
	// as failed when checking an omitted session's local anchor.
	if !complete {
		for id, source := range current.RecoveredBy {
			if current.Checkpoints[source].Retry {
				recovered[id] = source
			}
		}
	}
	for _, session := range served {
		if _, tracked := recovered[session.SessionID]; tracked || current.Checkpoints[session.LatestCheckpoint].Retry {
			recovered[session.SessionID] = session.LatestCheckpoint
		}
	}
	ledger := bmanifest.UnreadableCheckpoints(*current)
	ledger.RecoveredBy = recovered
	maps.DeleteFunc(recovered, func(id, _ string) bool { return !ledger.HasRecoveredSource(id) })
	changed := !maps.Equal(current.RecoveredBy, recovered)
	current.RecoveredBy = recovered
	return changed
}

// A session can move to another checkpoint, or leave a partial catalog,
// before its original checkpoint fails. Its local anchors still identify
// the failed source even when the current manifest no longer does.
func sessionsForFailedCheckpoints(brainDir string, failures []checkpointReadFailure, current unreadableCheckpoints) (map[string][]bmanifest.UnavailableSession, []exportSession) {
	out := make(map[string][]bmanifest.UnavailableSession)
	for _, failure := range failures {
		if failure.Class == checkpointReadUnreadable {
			out[failure.CheckpointID] = nil
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	type source struct{ checkpoint, session string }
	known := make(map[source]bool)
	var served []exportSession
	manifest, _ := bmanifest.Load(brainDir)
	if manifest != nil {
		served = manifest.Sessions
		for _, session := range manifest.Sessions {
			id := session.LatestCheckpoint
			if _, failed := out[id]; failed {
				known[source{id, session.SessionID}] = true
				out[id] = append(out[id], bmanifest.UnavailableSession{SessionID: session.SessionID, Branch: session.Branch})
			}
		}
	}
	// After a partial export, the replacement may have no catalog entry
	// or local anchor of its own. Keep its identity if it too fails.
	addMissing := func(id string, session bmanifest.UnavailableSession) {
		key := source{id, session.SessionID}
		if _, failed := out[id]; failed && !known[key] {
			known[key] = true
			out[id] = append(out[id], session)
		}
	}
	for _, record := range current.Checkpoints {
		for _, session := range record.Sessions {
			addMissing(current.RecoveredBy[session.SessionID], session)
		}
	}
	// Keep catalog evidence even if the local memory store cannot be read.
	// The visibility filter also checks the checkpoint on each anchor.
	records, _ := factstore.Load(brainDir)
	for _, rec := range records {
		if rec.Origin != factstore.OriginDistilled || factstore.HasExplicitAnchor(rec) {
			continue
		}
		for _, anchor := range rec.Provenance {
			if anchor.Transcript != "" && anchor.SessionID != "" {
				addMissing(anchor.CheckpointID, bmanifest.UnavailableSession{SessionID: anchor.SessionID, Branch: rec.Branch})
			}
		}
	}
	return out, served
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
	if ledger.empty() {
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

// Status reports the last known read failures until recovery.
type brainStatusUnreadableCheckpoints struct {
	Count           int                               `json:"count"`
	Checkpoints     []brainStatusUnreadableCheckpoint `json:"checkpoints"`
	NoLocalSessions bool                              `json:"no_local_sessions,omitempty"`
}

type brainStatusUnreadableCheckpoint struct {
	ID        string    `json:"id"`
	Reason    string    `json:"reason,omitempty"`
	FirstSeen time.Time `json:"first_seen"`
}

func statusUnreadableCheckpoints(brainDir string) *brainStatusUnreadableCheckpoints {
	ledger := loadUnreadableCheckpoints(brainDir)
	answered := ledger.answered()
	if len(answered) == 0 && !ledger.NoLocalSessions {
		return nil
	}
	out := &brainStatusUnreadableCheckpoints{
		Count:           len(answered),
		Checkpoints:     make([]brainStatusUnreadableCheckpoint, 0, len(answered)),
		NoLocalSessions: ledger.NoLocalSessions,
	}
	for id, record := range answered {
		out.Checkpoints = append(out.Checkpoints, brainStatusUnreadableCheckpoint{ID: id, Reason: record.Reason, FirstSeen: record.FirstSeen})
	}
	sort.Slice(out.Checkpoints, func(i, j int) bool { return out.Checkpoints[i].ID < out.Checkpoints[j].ID })
	return out
}

// notice is the one line status prints. IDs are listed in full so they can be
// pasted into `checkpoint explain`; past a few they are counted instead.
// "Could not read" rather than "missing": an older host's "not found" also
// covers a fetch that failed, and a coded fetch failure is no proof either way.
func (u *brainStatusUnreadableCheckpoints) notice() string {
	if u == nil {
		return ""
	}
	prefix := ""
	if u.NoLocalSessions {
		prefix = "Brain excludes local session memories from search and uploads."
	}
	if u.Count == 0 {
		return prefix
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
	line := fmt.Sprintf("%d %s Entire could not read", u.Count, plural(u.Count, "checkpoint"))
	if len(reasonList) > 0 {
		line += " (" + strings.Join(reasonList, ", ") + ")"
	}
	return strings.TrimSpace(prefix + " " + line + ": " + strings.Join(ids, ", "))
}

func (u *brainStatusUnreadableCheckpoints) remedy(brainCmd string) string {
	if u == nil {
		return ""
	}
	if len(u.Checkpoints) == 0 {
		if u.NoLocalSessions {
			return "fetch the missing checkpoints or run `" + brainCmd + " refresh`"
		}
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

// A manual export records failures before publishing and clears them only after success.
type unreadableCheckpointState struct {
	brainDir string
	previous unreadableCheckpoints
	// completeInventory says the export lists the whole catalog, so a
	// recorded checkpoint missing from its list is gone.
	completeInventory bool
	// A partial pass cannot clear a record it never listed. A complete
	// pass can retire it only after publishing the new catalog.
	unlisted map[string]bool
	recorded unreadableCheckpoints
}

func loadUnreadableCheckpointState(brainDir string, completeInventory bool) *unreadableCheckpointState {
	return &unreadableCheckpointState{
		brainDir:          brainDir,
		previous:          loadUnreadableCheckpoints(brainDir),
		completeInventory: completeInventory,
	}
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
		published, served := sessionsForFailedCheckpoints(s.brainDir, failures, current)
		s.recorded = nextUnreadableCheckpoints(previous, asked, failures, published, now)
		s.recorded.RecoveredBy = current.RecoveredBy
		s.recorded.NoLocalSessions = current.NoLocalSessions
		s.unlisted = make(map[string]bool)
		for id, record := range current.Checkpoints {
			if _, listed := s.recorded.Checkpoints[id]; listed {
				continue
			}
			// A later refusal would leave the old manifest serving these
			// sessions. A changed record may also postdate our inventory.
			loaded, known := s.previous.Checkpoints[id]
			if !s.completeInventory || (known && reflect.DeepEqual(loaded, record)) {
				s.unlisted[id] = true
				// A complete export can retire this record after publication.
				record.Retry = record.Retry || s.completeInventory
			}
			s.recorded.Checkpoints[id] = record
		}
		// The last successful catalog may already serve the failed
		// checkpoint's sessions through a different checkpoint.
		if len(served) > 0 && !current.NoLocalSessions {
			updateRecoveredSources(&s.recorded, served, false)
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
	if s == nil || s.recorded.empty() {
		return nil
	}
	return brainstore.WithBrainWriteLockContext(ctx, s.brainDir, func() error {
		return clearPublishedFailuresLocked(s.brainDir, s, nil)
	})
}

// A routed pass can clear only its own retries. A limited direct pass
// has no routed answers, but the checkpoints it published now read.
func clearPublishedFailuresLocked(brainDir string, routed *unreadableCheckpointState, direct []exportSession) error {
	current := loadUnreadableCheckpoints(brainDir)
	if current.empty() {
		return nil
	}
	read := make(map[string]bool, len(direct))
	for _, session := range direct {
		read[session.LatestCheckpoint] = true
	}
	manifest, err := bmanifest.Load(brainDir)
	if err != nil || manifest == nil {
		return err
	}
	served := servedSessionIDs(manifest.Sessions)
	// Only a published replacement can lift the hold. Partial exports
	// already carried omitted sources into their unavailable list.
	changed := current.NoLocalSessions
	current.NoLocalSessions = false
	for id, record := range current.Checkpoints {
		if routed != nil {
			saved := routed.recorded.Checkpoints[id]
			if !record.Retry || !saved.Retry {
				continue
			}
			if routed.unlisted[id] {
				// Another writer may have added a session since discovery.
				if routed.completeInventory && reflect.DeepEqual(record, saved) {
					delete(current.Checkpoints, id)
					changed = true
				}
				continue
			}
		} else if !read[id] {
			continue
		}
		before := len(record.Sessions)
		record.Sessions = slices.DeleteFunc(record.Sessions, func(session bmanifest.UnavailableSession) bool {
			return served[session.SessionID]
		})
		switch {
		case len(record.Sessions) == 0:
			delete(current.Checkpoints, id)
		case len(record.Sessions) < before || !record.Retry:
			record.Retry = true
			current.Checkpoints[id] = record
		default:
			continue
		}
		changed = true
	}
	recoveredChanged := updateRecoveredSources(&current, manifest.Sessions, routed != nil && routed.completeInventory)
	if recoveredChanged || changed {
		return saveUnreadableCheckpointsLocked(brainDir, current)
	}
	return nil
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

// Include retry records because a readable checkpoint can still lack
// transcripts. Partial exports preserve confirmed alternate sources.
func (s *unreadableCheckpointState) unavailableSessions() []bmanifest.UnavailableSession {
	if s == nil {
		return nil
	}
	ids := make([]string, 0, len(s.recorded.Checkpoints))
	for id := range s.recorded.Checkpoints {
		if !s.completeInventory || !s.unlisted[id] {
			ids = append(ids, id)
		}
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
	sessions := mergeUnavailableSessions(lists...)
	if !s.completeInventory {
		sessions = slices.DeleteFunc(sessions, func(session bmanifest.UnavailableSession) bool {
			return bmanifest.UnreadableCheckpoints(s.recorded).HasRecoveredSource(session.SessionID)
		})
	}
	return sessions
}
