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

// newPerCheckpointRefRepo makes an empty repository for git-refs fixtures.
func newPerCheckpointRefRepo(t *testing.T) string {
	t.Helper()
	gitHardenSkipUnsupported(t)
	repo := t.TempDir()
	gitHardenRun(t, repo, "init", "-q", "--template=", ".")
	gitHardenRun(t, repo, "config", "user.name", "Entire Brain Test")
	gitHardenRun(t, repo, "config", "user.email", "brain-test@example.invalid")
	gitHardenRun(t, repo, "config", "commit.gpgsign", "false")
	return repo
}

// perCheckpointRefFixture points the checkpoint ref for id at a new commit
// holding one session, and returns the ref and that commit.
func perCheckpointRefFixture(t *testing.T, repo, id, sessionID string) (ref, commit string) {
	t.Helper()
	commit = writeCheckpointRefCommit(t, repo, map[string]string{
		"metadata.json":   `{"checkpoint_id":"` + id + `","branch":"main","sessions":[{"metadata":"/0/metadata.json","transcript":"/0/full.jsonl"}]}`,
		"0/metadata.json": `{"checkpoint_id":"` + id + `","session_id":"` + sessionID + `","branch":"main","agent":"Claude Code","created_at":"2026-12-01T10:00:00Z"}`,
		"0/full.jsonl":    `{"type":"user","sessionId":"` + sessionID + `","message":{"role":"user","content":"why"}}` + "\n",
	})
	ref = checkpointRefPrefix + id[len(id)-2:] + "/" + id
	gitHardenRun(t, repo, "update-ref", ref, commit)
	return ref, commit
}

var perCheckpointFixtureIDs = []string{"01KVBJCWYA4YW6J5M9GP655H01", "01KVBJCWYA4YW6J5M9GP655H02", "01KVBJCWYA4YW6J5M9GP655H03"}

// loadCachedCheckpointSnapshot loads the local snapshot through the metadata
// cache at cachePath and saves the cache, as one export pass does.
func loadCachedCheckpointSnapshot(t *testing.T, runner CommandRunner, repo, cachePath string) map[string]selectedSession {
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

func selectedSessionIDs(selected map[string]selectedSession) []string {
	var sessions []string
	for _, session := range selected {
		sessions = append(sessions, session.SessionID)
	}
	return sessions
}

// TestIdleSnapshotListsNoUnmovedCheckpointRef is the part of issue 683 that
// grows with history: every watch tick loaded the local snapshot twice, and
// each load listed every git-refs checkpoint, so an idle tick spawned two
// `ls-tree` per checkpoint (plus a filter probe for each). A load over refs
// that have not moved must list none of them and select the same sessions.
func TestIdleSnapshotListsNoUnmovedCheckpointRef(t *testing.T) {
	t.Parallel()
	repo := newPerCheckpointRefRepo(t)
	ids := perCheckpointFixtureIDs
	refs := make([]string, len(ids))
	for i, id := range ids {
		refs[i], _ = perCheckpointRefFixture(t, repo, id, "session-"+id[len(id)-2:])
	}

	runner := &gitListingCountingRunner{}
	cachePath := filepath.Join(t.TempDir(), filepath.FromSlash(checkpointMetadataCachePath))
	load := func() map[string]selectedSession {
		t.Helper()
		return loadCachedCheckpointSnapshot(t, runner, repo, cachePath)
	}

	first := load()
	if len(first) != len(ids) {
		t.Fatalf("first load selected %d sessions, want %d: %v", len(first), len(ids), first)
	}
	for _, args := range runner.listings() {
		if slices.ContainsFunc(refs, func(ref string) bool { return slices.Contains(args, ref) }) {
			t.Fatalf("a cache miss listed the ref, which may have moved since enumeration, not the object it held: %v", args)
		}
	}

	second := load()
	if got := runner.listings(); len(got) != 0 {
		t.Fatalf("an idle load listed unmoved checkpoint refs again: %v", got)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(first)), slices.Sorted(maps.Keys(second))) {
		t.Fatalf("cached listings changed the selection: first %v, second %v", first, second)
	}

	// A moved ref costs exactly one listing: the commit it now holds.
	moved, movedCommit := perCheckpointRefFixture(t, repo, ids[1], "session-moved")
	third := load()
	got := runner.listings()
	if len(got) != 1 || slices.Contains(got[0], moved) || !slices.Contains(got[0], movedCommit) {
		t.Fatalf("a moved ref should be listed once, by its new commit id: %v", got)
	}
	if sessions := selectedSessionIDs(third); !slices.Contains(sessions, "session-moved") {
		t.Fatalf("the moved ref's new session was not read: %v", sessions)
	}
}

// A replace ref changes what git reads for a commit id without moving the
// ref, so a listing cached under that id would hide the replacement. With any
// replacement in the repository, every ref is listed live, as on main.
func TestReplaceRefBypassesTheCachedListing(t *testing.T) {
	t.Parallel()
	assertReplacementBypassesCachedListing(t, false)
}

func TestUpperCaseReplaceRefBypassesTheCachedListing(t *testing.T) {
	t.Parallel()
	assertReplacementBypassesCachedListing(t, true)
}

// Git appends the object id to GIT_REPLACE_REF_BASE with no separator, so a
// base without a trailing slash names refs like refs/custom<oid>.
func TestCustomReplaceRefBaseBypassesTheCachedListing(t *testing.T) {
	t.Setenv("GIT_REPLACE_REF_BASE", "refs/custom")
	assertReplacementBypassesCachedListing(t, false)
}

// Git reads only base+<object id> as a replacement, so a ref that merely
// shares a slashless base must not switch the cache off.
func TestRefSharingTheReplacePrefixKeepsTheCache(t *testing.T) {
	t.Setenv("GIT_REPLACE_REF_BASE", "refs/custom")
	repo := newPerCheckpointRefRepo(t)
	var commit string
	for _, id := range perCheckpointFixtureIDs {
		_, commit = perCheckpointRefFixture(t, repo, id, "session-"+id[len(id)-2:])
	}
	gitHardenRun(t, repo, "update-ref", "refs/custom-branch", commit)
	runner := &gitListingCountingRunner{}
	cachePath := filepath.Join(t.TempDir(), filepath.FromSlash(checkpointMetadataCachePath))
	loadCachedCheckpointSnapshot(t, runner, repo, cachePath)
	runner.listings()
	loadCachedCheckpointSnapshot(t, runner, repo, cachePath)
	if got := runner.listings(); len(got) != 0 {
		t.Fatalf("a ref that only shares the replace prefix switched the cache off: %v", got)
	}
}

func TestReplaceRefBaseFollowsGit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      bool
		value    string
		base     string
		listable bool
	}{
		{name: "unset", base: "refs/replace/", listable: true},
		{name: "no trailing slash", set: true, value: "refs/custom", base: "refs/custom", listable: true},
		{name: "trailing slash", set: true, value: "refs/custom/", base: "refs/custom/", listable: true},
		{name: "empty", set: true, value: "", base: "", listable: false},
		{name: "outside refs", set: true, value: "custom/", base: "custom/", listable: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("GIT_REPLACE_REF_BASE", tc.value)
			} else {
				t.Setenv("GIT_REPLACE_REF_BASE", "")
				if err := os.Unsetenv("GIT_REPLACE_REF_BASE"); err != nil {
					t.Fatal(err)
				}
			}
			base, listable := replaceRefBase()
			if base != tc.base || listable != tc.listable {
				t.Fatalf("replaceRefBase() = %q, %v; want %q, %v", base, listable, tc.base, tc.listable)
			}
			args := checkpointRefListingArgs()
			if hasPattern := slices.Contains(args, tc.base+"*"); hasPattern != tc.listable {
				t.Fatalf("listing args %v: replace pattern present=%v, want %v", args, hasPattern, tc.listable)
			}
		})
	}
}

func assertReplacementBypassesCachedListing(t *testing.T, upper bool) {
	t.Helper()
	repo := newPerCheckpointRefRepo(t)
	ids := perCheckpointFixtureIDs
	var replacedCommit string
	for i, id := range ids {
		_, commit := perCheckpointRefFixture(t, repo, id, "session-"+id[len(id)-2:])
		if i == 1 {
			replacedCommit = commit
		}
	}
	runner := &gitListingCountingRunner{}
	cachePath := filepath.Join(t.TempDir(), filepath.FromSlash(checkpointMetadataCachePath))
	loadCachedCheckpointSnapshot(t, runner, repo, cachePath)
	runner.listings()

	replacement := writeCheckpointRefCommit(t, repo, map[string]string{
		"metadata.json":   `{"checkpoint_id":"` + ids[1] + `","branch":"main","sessions":[{"metadata":"/0/metadata.json","transcript":"/0/full.jsonl"}]}`,
		"0/metadata.json": `{"checkpoint_id":"` + ids[1] + `","session_id":"session-replaced","branch":"main","agent":"Claude Code","created_at":"2026-12-01T11:00:00Z"}`,
		"0/full.jsonl":    `{"type":"user","sessionId":"session-replaced","message":{"role":"user","content":"why"}}` + "\n",
	})
	if upper {
		// Git honors a replace ref whose object id is written in upper case.
		base, _ := replaceRefBase()
		gitHardenRun(t, repo, "update-ref", base+strings.ToUpper(replacedCommit), replacement)
	} else {
		gitHardenRun(t, repo, "replace", replacedCommit, replacement)
	}

	selected := loadCachedCheckpointSnapshot(t, runner, repo, cachePath)
	if got := runner.listings(); len(got) != len(ids) {
		t.Fatalf("with a replace ref every checkpoint should be listed live, got %d listings: %v", len(got), got)
	}
	if sessions := selectedSessionIDs(selected); !slices.Contains(sessions, "session-replaced") {
		t.Fatalf("the replacement's session was not read: %v", sessions)
	}
}

// One checkpoint whose commit object is missing must not hide the others:
// reading an object while enumerating the namespace would fail the whole
// listing, so only that checkpoint may report unreadable.
func TestMissingCheckpointObjectLeavesSiblingsReadable(t *testing.T) {
	t.Parallel()
	repo := newPerCheckpointRefRepo(t)
	ids := perCheckpointFixtureIDs
	var broken string
	for i, id := range ids {
		ref, commit := perCheckpointRefFixture(t, repo, id, "session-"+id[len(id)-2:])
		if i == 1 {
			broken = ref
			if err := os.Remove(filepath.Join(repo, ".git", "objects", commit[:2], commit[2:])); err != nil {
				t.Fatalf("remove the commit object: %v", err)
			}
		}
	}
	runner := &gitListingCountingRunner{}

	listed, listWarnings := listLocalPerCheckpointRefIDs(context.Background(), runner, repo)
	if len(listed) != len(ids) {
		t.Fatalf("listed %d checkpoint ids, want %d: %v (warnings %v)", len(listed), len(ids), listed, listWarnings)
	}

	sources, warnings, enumerable := loadPerCheckpointSources(context.Background(), runner, repo, false, newCheckpointMetadataCache(nil))
	if !enumerable || len(sources) != len(ids) {
		t.Fatalf("enumerable=%v sources=%d, want true and %d (warnings %v)", enumerable, len(sources), len(ids), warnings)
	}
	for i, id := range ids {
		readable := len(sources[id].TreePaths) > 0
		if readable == (i == 1) {
			t.Fatalf("checkpoint %s readable=%v, want only the one with the missing object unreadable (warnings %v)", id, readable, warnings)
		}
	}
	if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, broken) && strings.Contains(w, "unreadable") }) {
		t.Fatalf("the missing checkpoint was not reported: %v", warnings)
	}
}

// Without an object id, the listing goes through the ref exactly as before
// and nothing is cached under a key that does not name the listed content.
func TestListCheckpointTreeAtWithoutAnObjectListsTheRef(t *testing.T) {
	t.Parallel()
	ref := checkpointRefPrefix + "01/01KVBJCWYA4YW6J5M9GP655H01"
	runner := &fakeCommandRunner{responses: map[string]fakeCommandResponse{
		fakeCommandKey("git", "ls-tree", "-r", ref): {stdout: "100644 blob 1111111111111111111111111111111111111111\tmetadata.json\n"},
	}}
	cache := newCheckpointMetadataCache(nil)
	for _, object := range []string{"", "-not-an-object-id", "1111"} {
		names, oids, _, err := listCheckpointTreeAt(context.Background(), runner, "/repo", false, ref, object, cache)
		if err != nil || string(names) != "metadata.json\n" || len(oids) != 1 {
			t.Fatalf("object %q: names=%q oids=%v err=%v", object, names, oids, err)
		}
	}
	if len(cache.nextListings) != 0 {
		t.Fatalf("a listing was cached without an object id: %v", cache.nextListings)
	}
}

// Ref listings persist beside the blobs, and a file written before they
// existed still loads its blobs.
func TestCheckpointMetadataCacheRoundTripsRefListings(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), filepath.FromSlash(checkpointMetadataCachePath))
	object := strings.Repeat("a", 40)
	listing := []byte("100644 blob " + strings.Repeat("b", 40) + "\tmetadata.json\n")

	cache := newCheckpointMetadataCache(nil)
	cache.active = true
	cache.next["oid-1"] = []byte("blob")
	cache.recordRefListing(object, listing)
	saveCheckpointMetadataCache(path, cache)

	reloaded := loadCheckpointMetadataCache(path)
	if got, ok := reloaded.refListing(object); !ok || string(got) != string(listing) {
		t.Fatalf("ref listing lost in the round trip: %q, %v", got, ok)
	}
	if _, ok := reloaded.nextListings[object]; !ok {
		t.Fatal("a served listing must be carried into the entries the next save persists")
	}
	if string(reloaded.prev["oid-1"]) != "blob" {
		t.Fatalf("blob lost beside the ref listing: %v", reloaded.prev)
	}

	// The shape an older binary writes: no listings field at all.
	cache = newCheckpointMetadataCache(nil)
	cache.active = true
	cache.next["oid-1"] = []byte("blob")
	cache.nextListings = nil
	saveCheckpointMetadataCache(path, cache)
	older := loadCheckpointMetadataCache(path)
	if string(older.prev["oid-1"]) != "blob" {
		t.Fatalf("a file without ref listings lost its blobs: %v", older.prev)
	}
	if _, ok := older.refListing(object); ok {
		t.Fatal("a file without ref listings served one")
	}
	older.recordRefListing(object, listing) // must not panic on the loaded cache
}
