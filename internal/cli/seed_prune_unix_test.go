//go:build !windows

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

// TestALiveButUnsyncedCopyIsPrunedLater: a document write that renamed its
// copy into place and then failed the directory sync fails the seed, but the
// copy is there. The brain store's pending marker was written before it, so
// the next refresh reseeds, and once the document is gone from the
// repository that seed removes the copy. Not parallel: the sync seam is
// process-wide.
func TestALiveButUnsyncedCopyIsPrunedLater(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{"README.md": "# readme\n"})
	store := newSeedPruneStore(t, repoDir)
	store.mustSeed("--worktree")
	writeSeedPruneFiles(t, repoDir, map[string]string{"docs/new.md": "# New\n\nThe zebra pipeline.\n"})

	copyPath := filepath.Join(store.brainDir, seedDirName, seedDocsDirName, "docs", "new.md")
	saved := brainstore.AtomicReplaceBeforeParentSync
	brainstore.AtomicReplaceBeforeParentSync = func(path string) error {
		if path == copyPath {
			return errors.New("sync failed")
		}
		return nil
	}
	t.Cleanup(func() { brainstore.AtomicReplaceBeforeParentSync = saved })

	err := store.seed("--worktree")
	brainstore.AtomicReplaceBeforeParentSync = saved
	if err == nil || !strings.Contains(err.Error(), "not durably synced") {
		t.Fatalf("refresh = %v; want the copy's sync failure", err)
	}
	if _, statErr := os.Lstat(copyPath); statErr != nil {
		t.Fatalf("the copy is not live: %v", statErr)
	}
	if !seedPrunePending(store.brainDir) {
		t.Fatal("a seed that failed after a copy left no pending marker")
	}

	if err := os.Remove(filepath.Join(repoDir, "docs", "new.md")); err != nil {
		t.Fatal(err)
	}
	store.mustSeed("--worktree")
	assertSeedDoc(t, store.brainDir, "docs/new.md", false)
	assertDocIndexLacks(t, store.brainDir, "zebra pipeline")
	if seedPrunePending(store.brainDir) {
		t.Error("the prune is still marked pending after a seed finished it")
	}
}
