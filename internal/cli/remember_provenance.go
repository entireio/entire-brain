package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// Complete source links before either manual or event-driven upload. An upload
// can contain several sessions; its trigger is not the source of every record.
//
// Returns how many authored records still lack a checkpoint link. The count can
// include teammates' pulled memories whose sessions were captured on another
// machine and may never appear here; the caller decides how to report it.
func prepareAuthoredProvenance(ctx context.Context, errW io.Writer, opts Options, repoDir, brainDir string) int {
	if err := linkRememberedCheckpoints(ctx, opts, repoDir, brainDir); err != nil {
		fmt.Fprintf(errW, "memory source links pending: %v\n", err)
	}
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

// pendingRememberSessions maps each checkpoint-less session anchor of an
// authored record to its capture-time floor: the anchor's AddedAt, or the
// record's CreatedAt for anchors written before AddedAt existed. A checkpoint
// captured before the floor predates the remember and is never evidence of it.
func pendingRememberSessions(record factmerge.Record) map[string]time.Time {
	pending := map[string]time.Time{}
	if record.Origin != factstore.OriginAuthored || record.Status != factmerge.StatusActive {
		return pending
	}
	for _, anchor := range record.Provenance {
		if anchor.SessionID == "" {
			continue
		}
		floor := anchor.AddedAt
		if floor.IsZero() {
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
	// ponytail: any pending session — including a teammate's pulled memory whose
	// session was captured on another machine — loads the local checkpoint
	// snapshot on every sync, and this path reads the metadata cache without
	// persisting it, so uncached checkpoints re-read from git each time. If that
	// gets hot, cache a per-generation no-match marker instead of rescanning.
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
		return nil
	}
	return saveRememberedCheckpoints(ctx, opts, brainDir, records, additions)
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
