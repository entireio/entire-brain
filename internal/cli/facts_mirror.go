package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// mirrorCounts reports what one mirror pass removed.
type mirrorCounts struct {
	FactsDeleted    int
	AnchorsStripped int
}

func (c mirrorCounts) empty() bool {
	return c.FactsDeleted == 0 && c.AnchorsStripped == 0
}

// checkpointCatalog is the mirror's membership set: every session the current
// checkpoint refs still back, keyed two ways. It includes the sessions the
// export dropped for want of locally servable bytes — those are still catalog
// members, not deletions.
type checkpointCatalog struct {
	ids  map[string]bool
	rels map[string]bool
}

// catalogFromManifest derives the membership set, or ok=false when this
// manifest cannot speak for the full checkpoint catalog (no session source,
// or a branch-scoped / checkpoint-limited export wrote a partial catalog).
func catalogFromManifest(manifest *exportManifest) (checkpointCatalog, bool) {
	catalog := checkpointCatalog{ids: map[string]bool{}, rels: map[string]bool{}}
	if !factstore.HasFullSessionCatalog(manifest) {
		return catalog, false
	}
	source := manifest.Sources.Sessions
	for _, session := range source.Sessions {
		if id := strings.TrimSpace(session.SessionID); id != "" {
			catalog.ids[id] = true
		}
		if rel := brainstore.NormalizeTranscriptPath(session.TranscriptPath); rel != "" {
			catalog.rels[rel] = true
		}
	}
	for _, session := range source.UnavailableSessions {
		if id := strings.TrimSpace(session.SessionID); id != "" {
			catalog.ids[id] = true
		}
	}
	return catalog, true
}

// warnLegacyTombstones reports a leftover exclusion policy from the removed
// brain-local privacy layer. The brain now mirrors the checkpoint refs, so a
// session the user excluded or purged re-enters every projection at the next
// refresh while its checkpoints still exist — the user must be told to delete
// those checkpoints instead of silently losing the exclusion.
func warnLegacyTombstones(out io.Writer, brainDir string) {
	data, err := os.ReadFile(filepath.Join(brainDir, filepath.FromSlash(brainstore.HistoryDirName), "tombstones.json"))
	if err != nil {
		return
	}
	var stones struct {
		Excluded map[string]json.RawMessage `json:"excluded"`
	}
	if json.Unmarshal(data, &stones) != nil || len(stones.Excluded) == 0 {
		return
	}
	ids := make([]string, 0, len(stones.Excluded))
	for id := range stones.Excluded {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	fmt.Fprintf(out, "warning: %s/tombstones.json records %d session exclusion(s) from the removed privacy layer; the brain now mirrors the checkpoint refs, so these sessions re-enter projections while their checkpoints exist.\n"+
		"  Delete their checkpoints (`entire checkpoint delete`) to keep them out, then remove the file. Sessions: %s\n",
		brainstore.HistoryDirName, len(stones.Excluded), strings.Join(ids, ", "))
}

// The CLI records explicit deletions in the clone's common Git directory.
// An older CLI, another clone, or a damaged file provides no deletion proof.
// Never derive this path from a supplied manifest.
func deletedCheckpointIDs(ctx context.Context, runner CommandRunner, repoDir string) map[string]bool {
	out, _, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, true, "rev-parse", "--git-common-dir")
	dir := strings.TrimSpace(string(out))
	if err != nil || dir == "" {
		return nil
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoDir, dir)
	}
	path := filepath.Join(dir, "entire-deleted-checkpoints.json")
	f, err := os.OpenFile(path, os.O_RDONLY|base.FileLockOpenFlags()|base.MemoryStateReadOpenFlags(), 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if base.RejectOpenFileAlias(path, f, "deleted checkpoints") != nil {
		return nil
	}
	data, err := base.SafeReadAll(f, base.DefaultMaxReadBytes, path)
	var list struct {
		IDs []string `json:"checkpoint_ids"`
	}
	if err != nil || json.Unmarshal(data, &list) != nil {
		return nil
	}
	ids := make(map[string]bool, len(list.IDs))
	for _, id := range list.IDs {
		if base.IsCheckpointID(id) {
			ids[id] = true
		}
	}
	return ids
}

// Absence alone hides a memory. Only remove an anchor after explicit deletion
// when no checkpoint still serves its session or lists it as unavailable.
func mirrorBrainToCheckpointCatalog(ctx context.Context, brainDir string, deletedIDs map[string]bool, now time.Time) (mirrorCounts, error) {
	var counts mirrorCounts
	if len(deletedIDs) == 0 {
		return counts, nil
	}
	err := brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		manifest, err := bmanifest.Load(brainDir)
		if err != nil {
			return err
		}
		catalog, ok := catalogFromManifest(manifest)
		if !ok {
			return nil
		}
		unreadable := loadUnreadableCheckpoints(brainDir).answered()
		confirmed := func(a factAnchor) bool {
			id := strings.TrimSpace(a.SessionID)
			_, skipped := unreadable[a.CheckpointID]
			return id != "" && deletedIDs[a.CheckpointID] && !skipped && !catalog.ids[id] &&
				!catalog.rels[brainstore.NormalizeTranscriptPath(a.Transcript)]
		}
		counts.FactsDeleted, counts.AnchorsStripped, err = dropDeletedAnchorsLocked(brainDir, confirmed, now)
		return err
	})
	return counts, err
}

func dropDeletedAnchorsLocked(brainDir string, confirmed func(factAnchor) bool, now time.Time) (int, int, error) {
	// Migrate first: this is a write entry point, so legacy branch files
	// (including stragglers an older binary wrote after migration) fold into
	// the flat store before the sweep reads it, and the sweep's one Write
	// covers everything.
	if _, err := factstore.MigrateRepository(brainDir); err != nil {
		return 0, 0, err
	}
	facts, err := factstore.Load(brainDir)
	if err != nil {
		return 0, 0, err
	}
	deletedTotal, strippedTotal := 0, 0
	{
		changed := false
		kept := make([]factRecord, 0, len(facts))
		for _, fact := range facts {
			if fact.Origin != factstore.OriginDistilled || fact.Status != factStatusActive || !hasLocalProvenance(fact) {
				kept = append(kept, fact)
				continue
			}
			// A compact anchor may be a teammate's only contribution. Remove
			// it only if this fact proves the local attribution and no other
			// local transcript for that session is still unconfirmed.
			removedSessions := map[string]bool{}
			for _, anchor := range fact.Provenance {
				if anchor.Transcript != "" {
					id := strings.TrimSpace(anchor.SessionID)
					if removed, seen := removedSessions[id]; !seen || removed {
						removedSessions[id] = confirmed(anchor)
					}
				}
			}
			remaining := fact.Provenance[:0:0]
			stripped := 0
			for _, anchor := range fact.Provenance {
				remove := confirmed(anchor)
				if anchor.Transcript == "" {
					remove = removedSessions[strings.TrimSpace(anchor.SessionID)] && anchor.AddedAt.IsZero() &&
						(anchor.CheckpointID == "" || remove)
				}
				if !remove {
					remaining = append(remaining, anchor)
					continue
				}
				stripped++
			}
			if stripped > 0 && len(remaining) == 0 {
				deletedTotal++
				changed = true
				continue
			}
			if stripped > 0 {
				fact.Provenance = remaining
				strippedTotal += stripped
				changed = true
			}
			kept = append(kept, fact)
		}
		if !changed {
			return deletedTotal, strippedTotal, nil
		}
		if err := factstore.Write(brainDir, kept); err != nil {
			return deletedTotal, strippedTotal, err
		}
	}
	return deletedTotal, strippedTotal, updateFactSourceManifestLocked(brainDir, now)
}
