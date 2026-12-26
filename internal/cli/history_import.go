package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// The first inventory is a closed set. The detached child must never extend
// it from a later manifest, even if a session continued on another branch.
type historyImport struct {
	Version int               `json:"version"`
	Total   int               `json:"total"`
	Covered int               `json:"covered,omitempty"`
	Skipped int               `json:"skipped,omitempty"`
	Pending map[string]string `json:"pending"`
}

func historyImportPath(storage repoStorage) string {
	return filepath.Join(filepath.Dir(storage.HeadPath), "history-import.json")
}

func readHistoryImport(path string) (*historyImport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var h historyImport
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, fmt.Errorf("read historical import: %w", err)
	}
	if h.Version != 1 || h.Pending == nil || h.Covered < 0 || h.Skipped < 0 || h.Total < len(h.Pending)+h.Covered+h.Skipped {
		return nil, errors.New("invalid historical import state")
	}
	return &h, nil
}

func (h *historyImport) skip(id string) {
	delete(h.Pending, id)
	h.Skipped++
}

func (h *historyImport) status() factsBackfillStatus {
	return factsBackfillStatus{Sessions: h.Total, Distilled: h.Total - len(h.Pending) - h.Covered - h.Skipped, Covered: h.Covered, Skipped: h.Skipped}
}

func preferHistoryRow(a, b exportSession) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	if (a.Branch == "") != (b.Branch == "") {
		return a.Branch != ""
	}
	if a.LatestCheckpoint != b.LatestCheckpoint {
		return a.LatestCheckpoint > b.LatestCheckpoint
	}
	if a.TranscriptPath != b.TranscriptPath {
		return a.TranscriptPath < b.TranscriptPath
	}
	return a.Branch < b.Branch
}

func latestHistoryRows(rows []exportSession) map[string]exportSession {
	latest := make(map[string]exportSession, len(rows))
	for _, row := range rows {
		if row.SessionID == "" {
			continue
		}
		if old, ok := latest[row.SessionID]; !ok || preferHistoryRow(row, old) {
			latest[row.SessionID] = row
		}
	}
	return latest
}

func historyIdentity(ctx context.Context, brainDir string, row exportSession) (string, error) {
	if row.LatestCheckpoint != "" {
		return "checkpoint:" + row.LatestCheckpoint, nil
	}
	data, err := readCanonicalHistoryTranscript(ctx, brainDir, row.TranscriptPath)
	if err != nil {
		return "", err
	}
	return distillSessionFingerprint(row, row.Branch, string(data), ""), nil
}

// A separate, short lock coordinates simultaneous setup commands. Never
// hold it across the consent prompt, child process or a model invocation.
func freezeHistory(ctx context.Context, storage repoStorage, covered map[string]bool) (*historyImport, bool, error) {
	path := historyImportPath(storage)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, false, err
	}
	lock, err := brainstore.AcquireFileLock(path+".lock", "history_import_locked", brainstore.BrainWriteLockTimeout)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()
	if h, err := readHistoryImport(path); !errors.Is(err, os.ErrNotExist) {
		return h, false, err
	}
	m, err := bmanifest.Load(storage.BrainDir)
	if err != nil {
		return nil, false, err
	}
	if m.Sources == nil || m.Sources.Sessions == nil {
		return nil, false, nil
	}
	source := m.Sources.Sessions
	latest := latestHistoryRows(source.Sessions)
	if len(latest) == 0 && len(source.UnavailableSessions) > 0 {
		return nil, false, errors.New("session inventory incomplete. Refresh the missing checkpoints before importing history")
	}
	// An export can be missing on one branch but readable on another.
	// Count each session once, just as we do for the selected exports.
	missing := make(map[string]bool)
	for _, row := range source.UnavailableSessions {
		if _, readable := latest[row.SessionID]; !readable && row.SessionID != "" {
			missing[row.SessionID] = true
		}
	}
	h := &historyImport{Version: 1, Total: len(latest) + len(missing), Skipped: len(missing), Pending: map[string]string{}}
	cache := loadDistillCache(storage.BrainDir)
	for id, row := range latest {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if historyCached(cache, m, row) {
			continue
		}
		if covered[coveredSessionKey(id, row.LatestCheckpoint)] {
			h.Covered++
			continue
		}
		key, err := historyIdentity(ctx, storage.BrainDir, row)
		if err != nil {
			return nil, false, err
		}
		h.Pending[id] = key
	}
	if err := writeJSONFile(path, h); err != nil {
		return nil, false, err
	}
	return h, true, nil
}

func historyCached(cache distillCache, m *exportManifest, row exportSession) bool {
	_, ok := cachedDistillSessionFingerprint(cache, resolveDistillBranch(m, row), row.SessionID)
	_, legacy := cache.Sessions[row.SessionID]
	return ok || legacy
}

// Match the original checkpoint even if a newer export is now available.
// Never read a replacement just because it has the same session ID.
func (h *historyImport) selectRows(ctx context.Context, dir string, rows []exportSession, covered map[string]bool) ([]exportSession, error) {
	matches := map[string]exportSession{}
	for _, row := range rows {
		want, ok := h.Pending[row.SessionID]
		if !ok {
			continue
		}
		if row.LatestCheckpoint == "" && strings.HasPrefix(want, "checkpoint:") {
			continue
		}
		key, err := historyIdentity(ctx, dir, row)
		if err != nil {
			return nil, err
		}
		if key != want {
			continue
		}
		if old, ok := matches[row.SessionID]; !ok || preferHistoryRow(row, old) {
			matches[row.SessionID] = row
		}
	}
	selected := make([]exportSession, 0, len(matches))
	for id := range h.Pending {
		row, ok := matches[id]
		if !ok {
			h.skip(id)
			continue
		}
		if covered[coveredSessionKey(id, row.LatestCheckpoint)] {
			delete(h.Pending, id)
			h.Covered++
			continue
		}
		selected = append(selected, row)
	}
	sortDistillSessions(selected, true)
	return selected, nil
}

func distillInputs(ctx context.Context, brainDir string, manifest *exportManifest, opts distillCommandOptions) ([]exportSession, error) {
	rows := manifest.Sources.Sessions.Sessions
	if opts.history != nil {
		return opts.history.selectRows(ctx, brainDir, rows, opts.covered)
	}
	sessions := append([]exportSession(nil), rows...)
	sortDistillSessions(sessions, opts.newestFirst)
	return sessions, nil
}
