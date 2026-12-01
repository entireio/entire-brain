package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// Complete source links before either manual or event-driven upload. An upload
// can contain several sessions; its trigger is not the source of every record.
func prepareAuthoredProvenance(ctx context.Context, errW io.Writer, opts Options, repoDir, brainDir string) {
	if err := linkRememberedCheckpoints(ctx, opts, repoDir, brainDir); err != nil {
		fmt.Fprintf(errW, "memory source links pending: %v\n", err)
	}
}

// countPendingProvenance reports how many records still lack a checkpoint
// link. Count after the sync's pull: it can add teammates' pending memories,
// retire records, or deliver anchors. The count can include memories whose
// sessions were captured on another machine; the caller decides how to report
// it.
func countPendingProvenance(brainDir string) int {
	pending := 0
	if records, err := factstore.Load(brainDir); err == nil {
		for _, record := range records {
			if len(pendingRememberSessions(record)) > 0 {
				pending++
			}
		}
	}
	return pending
}

func reportPendingProvenance(w io.Writer, pending int) {
	if pending > 0 {
		fmt.Fprintf(w, "authored memories without checkpoint links: %d (capture pending or on another machine)\n", pending)
	}
}

// pendingRememberSessions maps each checkpoint-less remember anchor of a
// record to its capture-time floor: the anchor's AddedAt, or the record's
// CreatedAt for authored anchors written before AddedAt existed. A checkpoint
// captured before the floor predates the remember and is never evidence of it.
//
// Only remember stamps AddedAt, so on a non-authored record (a distilled
// memory re-remembered by hand keeps its distilled origin through Upsert) an
// unstamped session anchor is distillation provenance, not a remember receipt,
// and stays out of linking and pending counts.
func pendingRememberSessions(record factmerge.Record) map[string]time.Time {
	pending := map[string]time.Time{}
	if record.Status != factmerge.StatusActive {
		return pending
	}
	authored := record.Origin == factstore.OriginAuthored
	for _, anchor := range record.Provenance {
		if anchor.SessionID == "" {
			continue
		}
		floor := anchor.AddedAt
		if floor.IsZero() {
			if !authored {
				continue
			}
			floor = record.CreatedAt
		}
		if current, ok := pending[anchor.SessionID]; !ok || floor.Before(current) {
			pending[anchor.SessionID] = floor
		}
	}
	for _, anchor := range record.Provenance {
		if anchor.CheckpointID != "" {
			delete(pending, anchor.SessionID)
		}
	}
	return pending
}

// linkRememberedCheckpoints attaches a checkpoint anchor to each authored
// record whose session anchor is still checkpoint-less.
//
// The rule is capture time, not transcript content: a checkpoint captured at
// or after the record's creation contains the creation conversation, because
// a capture writes the session's transcript up to that moment and every
// checkpoint of a session carries the full transcript (entireio/cli,
// `entire checkpoint delete --help`). A capture before creation cannot, so it
// is never used; the record stays pending until a qualifying capture exists.
func linkRememberedCheckpoints(ctx context.Context, opts Options, repoDir, brainDir string) error {
	records, err := factstore.Load(brainDir)
	if err != nil {
		return err
	}
	pendingByID := map[string]map[string]time.Time{}
	sessions := map[string]bool{}
	for _, record := range records {
		pending := pendingRememberSessions(record)
		if len(pending) == 0 {
			continue
		}
		pendingByID[record.ID] = pending
		for session := range pending {
			sessions[session] = true
		}
	}
	if len(sessions) == 0 {
		return nil
	}
	// A permanently pending session — a teammate's memory captured on another
	// machine, or a capture that never happens — would otherwise pay the full
	// snapshot scan on every sync. Skip it while nothing that feeds the scan has
	// changed; a capture or fetch moves a per-checkpoint ref or an aggregate tip
	// the reader consults, and any remember, retract, or link changes the
	// floors, so the marker can only defer work.
	markerPath := filepath.Join(brainDir, filepath.FromSlash(linkScanMarkerPath))
	fingerprint, fingerprintOK := linkScanFingerprint(ctx, opts, repoDir, pendingByID)
	if fingerprintOK && fingerprint == readLinkScanMarker(markerPath) {
		return nil
	}
	cache := loadCheckpointMetadataCache(filepath.Join(brainDir, filepath.FromSlash(checkpointMetadataCachePath)))
	snapshot, _, err := loadLocalCheckpointSnapshotLocalOnly(ctx, opts.Runner, repoDir, true, checkpointBranchDestinations{}, cache)
	if errors.Is(err, errCheckpointSnapshotUnavailable) {
		// A memory may upload before its checkpoint is available on this machine.
		// Leave the session anchor pending without changing normal sync output.
		return nil
	}
	if err != nil {
		return err
	}
	defer snapshot.Cleanup()
	// Only current snapshots for sessions with pending authored links. Historical
	// recovery is separate; do not scan every past checkpoint on each upload.
	selected := make([]selectedSession, 0, len(sessions))
	for _, session := range snapshot.Selected {
		if sessions[session.SessionID] {
			selected = append(selected, session)
		}
	}
	if len(selected) == 0 {
		if fingerprintOK {
			writeLinkScanMarker(markerPath, fingerprint)
		}
		return nil
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].CheckpointID != selected[j].CheckpointID {
			return selected[i].CheckpointID < selected[j].CheckpointID
		}
		return selected[i].SessionID < selected[j].SessionID
	})
	// The resolver walks the whole git history, so build it only once a link is
	// actually being made — a stuck pending session with an old checkpoint would
	// otherwise pay for that walk on every sync.
	var resolver *checkpointCommitResolver
	resolverBuilt := false
	additions := map[string][]factmerge.Anchor{}
	for _, session := range selected {
		for _, record := range records {
			floor, pending := pendingByID[record.ID][session.SessionID]
			if !pending || session.CreatedAt.Before(floor) {
				continue
			}
			if !resolverBuilt {
				resolver, resolverBuilt = newCheckpointCommitResolver(ctx, opts, repoDir), true
			}
			additions[record.ID] = append(additions[record.ID], factmerge.Anchor{
				SessionID: session.SessionID, CheckpointID: session.CheckpointID,
				Commit: resolver.commitFor(session.CheckpointID, record.Branch),
			})
		}
	}
	if len(additions) == 0 {
		if fingerprintOK {
			writeLinkScanMarker(markerPath, fingerprint)
		}
		return nil
	}
	return saveRememberedCheckpoints(ctx, opts, brainDir, records, additions)
}

// linkScanMarkerPath stores the fingerprint of the last link scan that
// attached nothing, so an unchanged repeat can skip the snapshot load.
const linkScanMarkerPath = "export/remember-link-scan.json"

type linkScanMarker struct {
	Fingerprint string `json:"fingerprint"`
}

// linkScanFingerprint hashes everything the link scan's outcome depends on:
// the checkpoint ref tips (two cheap local git reads) and the pending
// (record, session, floor) set. ok is false when the tips cannot be read, in
// which case the caller must scan.
func linkScanFingerprint(ctx context.Context, opts Options, repoDir string, pendingByID map[string]map[string]time.Time) (string, bool) {
	refs, _, err := runCheckpointGitWithPolicy(ctx, opts.Runner, repoDir, true, "for-each-ref", "--format=%(refname)%00%(objectname)", checkpointRefPrefix)
	if err != nil {
		return "", false
	}
	digest := sha256.New()
	digest.Write(refs)
	// Aggregate refs keep fixed names whose content moves, so each tip is read
	// separately — the same local and remote-tracking candidates the snapshot
	// reader consults, so a fetched teammate checkpoint invalidates the marker.
	// An absent ref is a valid, stable state.
	for _, ref := range aggregateCheckpointRefs(ctx, opts.Runner, repoDir, true) {
		tip := "absent"
		if out, _, tipErr := runCheckpointGitWithPolicy(ctx, opts.Runner, repoDir, true, "rev-parse", "--verify", ref); tipErr == nil {
			tip = strings.TrimSpace(string(out))
		}
		fmt.Fprintf(digest, "\x00%s\x00%s", ref, tip)
	}
	lines := make([]string, 0, len(pendingByID))
	for id, pending := range pendingByID {
		for session, floor := range pending {
			lines = append(lines, id+"\x00"+session+"\x00"+floor.UTC().Format(time.RFC3339Nano))
		}
	}
	sort.Strings(lines)
	fmt.Fprintf(digest, "\x00%s", strings.Join(lines, "\x1e"))
	return hex.EncodeToString(digest.Sum(nil)), true
}

func readLinkScanMarker(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var marker linkScanMarker
	if json.Unmarshal(data, &marker) != nil {
		return ""
	}
	return marker.Fingerprint
}

// writeLinkScanMarker is best-effort: a lost marker only costs one rescan.
func writeLinkScanMarker(path, fingerprint string) {
	data, err := json.Marshal(linkScanMarker{Fingerprint: fingerprint})
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}

func saveRememberedCheckpoints(ctx context.Context, opts Options, brainDir string, observed []factmerge.Record, additions map[string][]factmerge.Anchor) error {
	originals := map[string]factmerge.Record{}
	for _, record := range observed {
		originals[record.ID] = record
	}
	return brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		current, err := factstore.Load(brainDir)
		if err != nil {
			return err
		}
		changed := false
		for i := range current {
			record := &current[i]
			if len(additions[record.ID]) == 0 || !reflect.DeepEqual(*record, originals[record.ID]) {
				continue
			}
			// Not redundant with the DeepEqual guard: one session can select a
			// checkpoint per branch, so additions can carry two anchors for the
			// same session. Deleting from pending below keeps only the first.
			pending := pendingRememberSessions(*record)
			for _, anchor := range additions[record.ID] {
				if _, ok := pending[anchor.SessionID]; !ok {
					continue
				}
				record.Provenance = append(record.Provenance, anchor)
				delete(pending, anchor.SessionID)
				if now := opts.Now().UTC(); now.After(record.UpdatedAt) {
					record.UpdatedAt = now
				}
				changed = true
			}
		}
		if !changed {
			return nil
		}
		if err := factstore.Write(brainDir, current); err != nil {
			return err
		}
		return updateFactSourceManifestRecordsLocked(brainDir, opts.Now().UTC(), current)
	})
}
