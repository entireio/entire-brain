package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/entireio/cli/transcript"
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

func pendingRememberSessions(record factmerge.Record) map[string]bool {
	pending := map[string]bool{}
	if record.Origin != factstore.OriginAuthored || record.Status != factmerge.StatusActive {
		return pending
	}
	for _, anchor := range record.Provenance {
		if anchor.SessionID != "" {
			pending[anchor.SessionID] = true
		}
	}
	for _, anchor := range record.Provenance {
		if anchor.CheckpointID != "" {
			delete(pending, anchor.SessionID)
		}
	}
	return pending
}

func linkRememberedCheckpoints(ctx context.Context, opts Options, repoDir, brainDir string) error {
	records, err := factstore.Load(brainDir)
	if err != nil {
		return err
	}
	sessions := map[string]bool{}
	for _, record := range records {
		for session := range pendingRememberSessions(record) {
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
	snapshot.ReadPinned = true
	// Only current snapshots for sessions with pending authored links. Historical
	// recovery is separate; do not scan every past checkpoint on each upload.
	selected := make([]selectedSession, 0, len(sessions))
	for _, session := range snapshot.Selected {
		if sessions[session.SessionID] {
			selected = append(selected, session)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].CheckpointID != selected[j].CheckpointID {
			return selected[i].CheckpointID < selected[j].CheckpointID
		}
		return selected[i].SessionID < selected[j].SessionID
	})
	additions := map[string][]factmerge.Anchor{}
	resolver := newCheckpointCommitResolver(ctx, opts, repoDir)
	var sourceErrors []error
	for _, session := range selected {
		sourcePath := session.SourceTranscriptPath
		if session.CompactTranscriptPath != "" {
			sourcePath = session.CompactTranscriptPath
		}
		data, readErr := readSnapshotTranscriptFromSource(ctx, opts.Runner, snapshot, session.SourceKey, sourcePath)
		if readErr != nil {
			sourceErrors = append(sourceErrors, fmt.Errorf("checkpoint %s session %s: %w", session.CheckpointID, session.SessionID, readErr))
			continue
		}
		lines, parseErr := transcript.Parse(data, transcript.Options{Agent: session.Agent})
		if parseErr != nil {
			sourceErrors = append(sourceErrors, fmt.Errorf("checkpoint %s session %s: %w", session.CheckpointID, session.SessionID, parseErr))
			continue
		}
		for _, record := range records {
			if !pendingRememberSessions(record)[session.SessionID] {
				continue
			}
			if !transcriptRemembersRecord(lines, record, session.SessionID) {
				continue
			}
			additions[record.ID] = append(additions[record.ID], factmerge.Anchor{
				SessionID: session.SessionID, CheckpointID: session.CheckpointID,
				Commit: resolver.commitFor(session.CheckpointID, record.Branch),
			})
		}
	}
	if len(additions) > 0 {
		sourceErrors = append(sourceErrors, saveRememberedCheckpoints(ctx, opts, brainDir, records, additions))
	}
	return errors.Join(sourceErrors...)
}

// The shared transcript parser pairs native/compact tool calls with their
// results. A mention in user/assistant prose is never a creation receipt.
func transcriptRemembersRecord(lines []transcript.Line, record factmerge.Record, sessionID string) bool {
	for _, line := range lines {
		if line.Type != transcript.TypeAssistant {
			continue
		}
		for _, use := range etfToolUses(&line) {
			if use.status != transcript.ToolStatusSuccess {
				continue
			}
			command := shellCommandFromInput(use.name, use.input)
			if !isRememberCommand(command) {
				continue
			}
			expected := fmt.Sprintf("remembered %s [%s] %s on %s", record.ID, factstore.KindOrInferred(record), strings.Join(record.Paths, ","), record.Branch)
			for _, outputLine := range strings.Split(use.output, "\n") {
				if strings.TrimSpace(outputLine) == expected {
					return true
				}
			}
			// Shell tools can wrap stdout in a status envelope. Decode from a JSON
			// object boundary and verify the complete record, not an id substring.
			for offset := 0; offset < len(use.output); {
				start := strings.IndexByte(use.output[offset:], '{')
				if start < 0 {
					break
				}
				offset += start
				var saved factmerge.Record
				err := json.NewDecoder(strings.NewReader(use.output[offset:])).Decode(&saved)
				if err == nil && saved.ID == record.ID && saved.Text == record.Text && saved.Origin == factstore.OriginAuthored && saved.CreatedAt.Equal(record.CreatedAt) {
					for _, anchor := range saved.Provenance {
						if anchor.SessionID == sessionID {
							return true
						}
					}
				}
				offset++
			}
		}
	}
	return false
}

// Accept direct CLI calls, including an absolute executable path. Shell scripts
// and wrappers remain unlinked when their execution cannot be established.
func isRememberCommand(command string) bool {
	fields := strings.Fields(command)
	if len(fields) < 2 {
		return false
	}
	switch commandBasename(fields[0]) {
	case "entire":
		return len(fields) >= 3 && fields[1] == "brain" && fields[2] == "remember"
	case "entire-brain":
		return fields[1] == "remember"
	default:
		return false
	}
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
			pending := pendingRememberSessions(*record)
			for _, anchor := range additions[record.ID] {
				if !pending[anchor.SessionID] {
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
