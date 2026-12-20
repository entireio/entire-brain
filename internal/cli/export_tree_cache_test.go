package cli

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// gitListingCountingRunner runs real git per call and records each git
// argv. It does not claim CatFileBatchAllowed, so every object read is a
// separate, counted process and no batch child outlives the test.
type gitListingCountingRunner struct {
	inner ExecRunner
	mu    sync.Mutex
	calls [][]string
}

func (r *gitListingCountingRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, []byte, error) {
	r.record(name, args)
	return r.inner.Run(ctx, dir, name, args...)
}

func (r *gitListingCountingRunner) RunWithEnv(ctx context.Context, dir string, env map[string]string, name string, args ...string) ([]byte, []byte, error) {
	r.record(name, args)
	return r.inner.RunWithEnv(ctx, dir, env, name, args...)
}

func (r *gitListingCountingRunner) record(name string, args []string) {
	if name != "git" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, slices.Clone(args))
}

// listings returns every `ls-tree` argv since the last call, and forgets them.
func (r *gitListingCountingRunner) listings() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out [][]string
	for _, args := range r.calls {
		if len(args) > 0 && args[0] == "ls-tree" {
			out = append(out, args)
		}
	}
	r.calls = nil
	return out
}

// writeCheckpointRefCommit stores files as a commit through a private index,
// so the fixture never touches a worktree, and returns the commit id.
func writeCheckpointRefCommit(t *testing.T, repo string, files map[string]string) string {
	t.Helper()
	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(t.TempDir(), "index"))
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=" + gitHooksDisabledPath}, args...)...)
		cmd.Dir = repo
		cmd.Env = env
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		oid := git(files[path], "hash-object", "-w", "--stdin")
		git("", "update-index", "--add", "--cacheinfo", "100644,"+oid+","+path)
	}
	return git("checkpoint\n", "commit-tree", git("", "write-tree"))
}

func perCheckpointRefFixture(t *testing.T, repo, id, sessionID string) string {
	t.Helper()
	commit := writeCheckpointRefCommit(t, repo, map[string]string{
		"metadata.json":   `{"checkpoint_id":"` + id + `","branch":"main","sessions":[{"metadata":"/0/metadata.json","transcript":"/0/full.jsonl"}]}`,
		"0/metadata.json": `{"checkpoint_id":"` + id + `","session_id":"` + sessionID + `","branch":"main","agent":"Claude Code","created_at":"2026-12-01T10:00:00Z"}`,
		"0/full.jsonl":    `{"type":"user","sessionId":"` + sessionID + `","message":{"role":"user","content":"why"}}` + "\n",
	})
	ref := checkpointRefPrefix + id[len(id)-2:] + "/" + id
	gitHardenRun(t, repo, "update-ref", ref, commit)
	return ref
}

// TestIdleSnapshotListsNoUnmovedCheckpointTree is the part of issue 683 that
// grows with history: every watch tick loaded the local snapshot twice, and
// each load listed every git-refs checkpoint tree, so an idle tick spawned two
// `ls-tree` per checkpoint (plus a filter probe for each). A load over refs
// that have not moved must list none of them and select the same sessions.
func TestIdleSnapshotListsNoUnmovedCheckpointTree(t *testing.T) {
	t.Parallel()
	gitHardenSkipUnsupported(t)
	repo := t.TempDir()
	gitHardenRun(t, repo, "init", "-q", "--template=", ".")
	gitHardenRun(t, repo, "config", "user.name", "Entire Brain Test")
	gitHardenRun(t, repo, "config", "user.email", "brain-test@example.invalid")
	gitHardenRun(t, repo, "config", "commit.gpgsign", "false")
	ids := []string{"01KVBJCWYA4YW6J5M9GP655H01", "01KVBJCWYA4YW6J5M9GP655H02", "01KVBJCWYA4YW6J5M9GP655H03"}
	refs := make([]string, len(ids))
	for i, id := range ids {
		refs[i] = perCheckpointRefFixture(t, repo, id, "session-"+id[len(id)-2:])
	}

	runner := &gitListingCountingRunner{}
	cachePath := filepath.Join(t.TempDir(), filepath.FromSlash(checkpointMetadataCachePath))
	load := func() map[string]selectedSession {
		t.Helper()
		cache := loadCheckpointMetadataCache(cachePath)
		snapshot, warnings, err := loadLocalCheckpointUnionSnapshot(context.Background(), runner, repo, checkpointBackendGitBranch, false, 0, checkpointBranchDestinations{}, nil, cache, true)
		if err != nil {
			t.Fatalf("load snapshot: %v (warnings %v)", err, warnings)
		}
		defer snapshot.Cleanup()
		saveCheckpointMetadataCache(cachePath, cache)
		return snapshot.Selected
	}

	first := load()
	if len(first) != len(ids) {
		t.Fatalf("first load selected %d sessions, want %d: %v", len(first), len(ids), first)
	}
	for _, args := range runner.listings() {
		if slices.ContainsFunc(refs, func(ref string) bool { return slices.Contains(args, ref) }) {
			t.Fatalf("a cache miss listed the ref, which may have moved since enumeration, not its tree: %v", args)
		}
	}

	second := load()
	if got := runner.listings(); len(got) != 0 {
		t.Fatalf("an idle load listed unmoved checkpoint trees again: %v", got)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(first)), slices.Sorted(maps.Keys(second))) {
		t.Fatalf("cached listings changed the selection: first %v, second %v", first, second)
	}

	// A moved ref costs exactly one listing: its new tree.
	moved := perCheckpointRefFixture(t, repo, ids[1], "session-moved")
	third := load()
	got := runner.listings()
	if len(got) != 1 || slices.Contains(got[0], moved) {
		t.Fatalf("a moved ref should be listed once, by tree id: %v", got)
	}
	var sessions []string
	for _, session := range third {
		sessions = append(sessions, session.SessionID)
	}
	if !slices.Contains(sessions, "session-moved") {
		t.Fatalf("the moved ref's new session was not read: %v", sessions)
	}
}

// Without a tree id, the listing goes through the ref exactly as before and
// nothing is cached under a key that does not name the listed content.
func TestListCheckpointTreeAtWithoutATreeListsTheRef(t *testing.T) {
	t.Parallel()
	ref := checkpointRefPrefix + "01/01KVBJCWYA4YW6J5M9GP655H01"
	runner := &fakeCommandRunner{responses: map[string]fakeCommandResponse{
		fakeCommandKey("git", "ls-tree", "-r", ref): {stdout: "100644 blob 1111111111111111111111111111111111111111\tmetadata.json\n"},
	}}
	cache := newCheckpointMetadataCache(nil)
	for _, tree := range []string{"", "-not-an-object-id", "1111"} {
		names, oids, _, err := listCheckpointTreeAt(context.Background(), runner, "/repo", false, ref, tree, cache)
		if err != nil || string(names) != "metadata.json\n" || len(oids) != 1 {
			t.Fatalf("tree %q: names=%q oids=%v err=%v", tree, names, oids, err)
		}
	}
	if len(cache.nextTrees) != 0 {
		t.Fatalf("a listing was cached without a tree id: %v", cache.nextTrees)
	}
}

// Tree listings persist beside the blobs, and a file written before they
// existed still loads its blobs.
func TestCheckpointMetadataCacheRoundTripsTreeListings(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), filepath.FromSlash(checkpointMetadataCachePath))
	tree := strings.Repeat("a", 40)
	listing := []byte("100644 blob " + strings.Repeat("b", 40) + "\tmetadata.json\n")

	cache := newCheckpointMetadataCache(nil)
	cache.active = true
	cache.next["oid-1"] = []byte("blob")
	cache.recordTreeListing(tree, listing)
	saveCheckpointMetadataCache(path, cache)

	reloaded := loadCheckpointMetadataCache(path)
	if got, ok := reloaded.treeListing(tree); !ok || string(got) != string(listing) {
		t.Fatalf("tree listing lost in the round trip: %q, %v", got, ok)
	}
	if _, ok := reloaded.nextTrees[tree]; !ok {
		t.Fatal("a served listing must be carried into the entries the next save persists")
	}
	if string(reloaded.prev["oid-1"]) != "blob" {
		t.Fatalf("blob lost beside the tree listing: %v", reloaded.prev)
	}

	// The shape an older binary writes: no trees field at all.
	cache = newCheckpointMetadataCache(nil)
	cache.active = true
	cache.next["oid-1"] = []byte("blob")
	cache.nextTrees = nil
	saveCheckpointMetadataCache(path, cache)
	older := loadCheckpointMetadataCache(path)
	if string(older.prev["oid-1"]) != "blob" {
		t.Fatalf("a file without tree listings lost its blobs: %v", older.prev)
	}
	if _, ok := older.treeListing(tree); ok {
		t.Fatal("a file without tree listings served one")
	}
	older.recordTreeListing(tree, listing) // must not panic on the loaded cache
}
