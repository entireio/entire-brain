package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	clibase "github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
	"github.com/spf13/cobra"
)

// A reseed used to only ever add to seed/docs: a document that left the
// repository kept its copy, and the doc index kept returning it. These tests
// cover the two ways that happened in the brain store, the files the prune
// must not touch, and an --output other than the store, which is not pruned.

func seedPruneRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repoDir := t.TempDir()
	gitAt(t, repoDir, "init", "-q")
	gitAt(t, repoDir, "config", "user.name", "Seed Test")
	gitAt(t, repoDir, "config", "user.email", "seed@example.com")
	gitAt(t, repoDir, "config", "commit.gpgsign", "false")
	writeSeedPruneFiles(t, repoDir, files)
	gitAt(t, repoDir, "add", "-A")
	gitAt(t, repoDir, "commit", "-q", "-m", "initial")
	return repoDir
}

func writeSeedPruneFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// seedPruneOutput returns an explicit --output that is not the brain store
// and holds files of its own. An --update output must be missing, empty or a
// brain (issue #637), so a first seed of repoDir with args makes it a brain,
// and files then land in it as the output's own: no seed recorded them.
func seedPruneOutput(t *testing.T, repoDir string, files map[string]string, args ...string) string {
	t.Helper()
	outputDir := filepath.Join(t.TempDir(), "out")
	seedPruneRun(t, repoDir, outputDir, append(args, "--update")...)
	writeSeedPruneFiles(t, outputDir, files)
	return outputDir
}

// seedPruneRun seeds repoDir into outputDir with no agent.
func seedPruneRun(t *testing.T, repoDir, outputDir string, args ...string) {
	t.Helper()
	opts := Options{Version: "test", Env: semanticTestEnv(t, repoDir), Runner: ExecRunner{}}
	argv := append([]string{"refresh", "seed", "--agent", "none", "--output", outputDir}, args...)
	if out, err := execute(t, NewRootCommand(opts), append(argv, repoDir)...); err != nil {
		t.Fatalf("seed %v: %v\n%s", args, err, out)
	}
}

func assertSeedDoc(t *testing.T, outputDir, rel string, want bool) {
	t.Helper()
	_, err := os.Lstat(filepath.Join(outputDir, seedDirName, seedDocsDirName, filepath.FromSlash(rel)))
	switch {
	case want && err != nil:
		t.Errorf("seed/docs/%s should be there: %v", rel, err)
	case !want && err == nil:
		t.Errorf("seed/docs/%s is still there", rel)
	}
}

func assertDocIndexLacks(t *testing.T, outputDir, text string) {
	t.Helper()
	records, _, _, err := loadDocRecordsFromSeed(outputDir)
	if err != nil {
		t.Fatalf("load doc records: %v", err)
	}
	for _, record := range records {
		if strings.Contains(record.Text, text) {
			t.Errorf("the doc index still returns %q from %s", text, record.Path)
		}
	}
}

// seedPruneBrainStore returns options for seeding repoDir into its brain
// store, and the store's directory.
func seedPruneBrainStore(t *testing.T, repoDir string) (Options, string) {
	t.Helper()
	opts := Options{Version: "test", Env: semanticTestEnv(t, repoDir), Runner: ExecRunner{}}
	storage, err := repoStoragePaths(context.Background(), opts.Runner, opts.Env, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	return opts, storage.BrainDir
}

// assertSeedWarns checks that the seed manifest in outputDir records a
// warning naming text.
func assertSeedWarns(t *testing.T, outputDir, text string) {
	t.Helper()
	manifest, err := bmanifest.Load(outputDir)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Sources == nil || manifest.Sources.Seed == nil || !strings.Contains(strings.Join(manifest.Sources.Seed.Warnings, "\n"), text) {
		t.Errorf("the seed manifest records no warning naming %s: %+v", text, manifest.Sources)
	}
}

// seedPruneStore seeds one repository into its brain store with no agent.
type seedPruneStore struct {
	t        *testing.T
	opts     Options
	repoDir  string
	brainDir string
}

func newSeedPruneStore(t *testing.T, repoDir string) *seedPruneStore {
	t.Helper()
	opts, brainDir := seedPruneBrainStore(t, repoDir)
	return &seedPruneStore{t: t, opts: opts, repoDir: repoDir, brainDir: brainDir}
}

func (s *seedPruneStore) seed(args ...string) error {
	s.t.Helper()
	argv := append([]string{"refresh", "seed", "--agent", "none"}, args...)
	out, err := execute(s.t, NewRootCommand(s.opts), append(argv, s.repoDir)...)
	if err != nil {
		s.t.Logf("seed %v: %v\n%s", args, err, out)
	}
	return err
}

func (s *seedPruneStore) mustSeed(args ...string) {
	s.t.Helper()
	if err := s.seed(args...); err != nil {
		s.t.Fatal(err)
	}
}

// writeAndPruneSeedDoc copies the one document rel from repoDir into the
// brain store outputDir's seed, and then prunes as runSeed does once the
// refresh commits.
func writeAndPruneSeedDoc(t *testing.T, repoDir, outputDir, rel string) *seedScanResult {
	t.Helper()
	scan := &seedScanResult{
		RepoDir: repoDir,
		Files:   []seedFileIndexEntry{{Path: rel, Included: true, Reason: "included"}},
		Docs:    []seedDocument{{Path: rel, SeedPath: "seed/docs/" + rel, Reason: "included"}},
	}
	if err := writeSeedDocs(outputDir, scan); err != nil {
		t.Fatalf("write seed docs: %v", err)
	}
	pruneSeedDocs(outputDir, scan, true)
	return scan
}

func TestReseedRemovesDocumentsDeletedFromTheRepository(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{
		"README.md":          "# readme\n",
		"docs/old.md":        "# Old guide\n\nDeploy with the retired zebra pipeline.\n",
		"docs/keep/guide.md": "# Guide\n",
	})
	store := newSeedPruneStore(t, repoDir)
	store.mustSeed()
	assertSeedDoc(t, store.brainDir, "docs/old.md", true)

	gitAt(t, repoDir, "rm", "-q", "docs/old.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "drop old doc")
	store.mustSeed()

	assertSeedDoc(t, store.brainDir, "docs/old.md", false)
	assertSeedDoc(t, store.brainDir, "README.md", true)
	assertSeedDoc(t, store.brainDir, "docs/keep/guide.md", true)
	assertDocIndexLacks(t, store.brainDir, "zebra pipeline")
	if seedPrunePending(store.brainDir) {
		t.Error("a seed that finished left its prune marked pending")
	}
}

func TestCleanReseedRemovesADocumentOnlyTheWorktreeHad(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{"README.md": "# readme\n"})
	writeSeedPruneFiles(t, repoDir, map[string]string{
		"docs/drafts/draft.md": "# Draft\n\nAn untracked zebra pipeline note.\n",
	})
	store := newSeedPruneStore(t, repoDir)
	store.mustSeed("--worktree")
	assertSeedDoc(t, store.brainDir, "docs/drafts/draft.md", true)

	if err := os.RemoveAll(filepath.Join(repoDir, "docs")); err != nil {
		t.Fatal(err)
	}
	store.mustSeed()

	assertSeedDoc(t, store.brainDir, "docs/drafts/draft.md", false)
	// The directories it emptied go with it.
	assertSeedDoc(t, store.brainDir, "docs", false)
	assertSeedDoc(t, store.brainDir, "README.md", true)
	assertDocIndexLacks(t, store.brainDir, "zebra pipeline")
}

// TestAnotherOutputKeepsAndNamesItsOldDocuments: an --output other than the
// brain store may hold files no seed there wrote, so a reseed into it removes
// nothing. The document it no longer copies stays, and the seed names it in a
// warning, in the manifest and in seed/risks.md, rather than in silence. No
// pending marker goes there either.
func TestAnotherOutputKeepsAndNamesItsOldDocuments(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{
		"README.md":   "# readme\n",
		"docs/old.md": "# Old guide\n",
	})
	outputDir := filepath.Join(t.TempDir(), "out")
	seedPruneRun(t, repoDir, outputDir)
	gitAt(t, repoDir, "rm", "-q", "docs/old.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "drop old doc")
	seedPruneRun(t, repoDir, outputDir, "--update")

	assertSeedDoc(t, outputDir, "docs/old.md", true)
	assertSeedDoc(t, outputDir, "README.md", true)
	assertSeedWarns(t, outputDir, "old seed documents kept")
	assertSeedWarns(t, outputDir, "seed/docs/docs/old.md")
	risks, err := os.ReadFile(filepath.Join(outputDir, seedDirName, "risks.md"))
	if err != nil || !strings.Contains(string(risks), "seed/docs/docs/old.md") {
		t.Errorf("the kept document is not in seed/risks.md: %v\n%s", err, risks)
	}
	if seedPrunePending(outputDir) {
		t.Error("a seed into another output wrote the brain store's pending marker")
	}
}

// TestAnOutputInsideTheRepositoryNamesItsOldDocuments: an --output inside
// the repository overlaps it, which stops the brain store's prune. Another
// output removes nothing anyway, so it still names the documents it kept.
func TestAnOutputInsideTheRepositoryNamesItsOldDocuments(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{
		"README.md":   "# readme\n",
		"docs/old.md": "# Old guide\n",
	})
	outputDir := filepath.Join(repoDir, "out")
	seedPruneRun(t, repoDir, outputDir)
	gitAt(t, repoDir, "rm", "-q", "docs/old.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "drop old doc")
	seedPruneRun(t, repoDir, outputDir, "--update")

	assertSeedDoc(t, outputDir, "docs/old.md", true)
	assertSeedWarns(t, outputDir, "old seed documents kept")
	assertSeedWarns(t, outputDir, "seed/docs/docs/old.md")
}

// TestKeptDocumentsWarningIsBounded: the warning for an --output's kept
// documents names at most seedKeptDocsShown of them and counts the rest.
func TestKeptDocumentsWarningIsBounded(t *testing.T) {
	t.Parallel()
	outputDir := t.TempDir()
	files := map[string]string{}
	for i := range seedKeptDocsShown + 3 {
		files["seed/docs/old"+strconv.Itoa(i)+".md"] = "# Old\n"
	}
	writeSeedPruneFiles(t, outputDir, files)
	scan := &seedScanResult{RepoDir: t.TempDir(), writtenDocs: map[string]bool{}}
	if retry := pruneSeedDocs(outputDir, scan, false); retry {
		t.Error("a prune of another output asked for a retry")
	}
	if len(scan.Warnings) != 1 || !strings.Contains(scan.Warnings[0], strconv.Itoa(seedKeptDocsShown+3)+" files") || !strings.Contains(scan.Warnings[0], " and 3 more") {
		t.Errorf("warnings = %q; want one that counts every kept file and names the first %d", scan.Warnings, seedKeptDocsShown)
	}
	if entries, err := os.ReadDir(filepath.Join(outputDir, seedDirName, seedDocsDirName)); err != nil || len(entries) != seedKeptDocsShown+3 {
		t.Errorf("another output's seed/docs holds %d entries (%v); want all %d kept", len(entries), err, seedKeptDocsShown+3)
	}
}

// TestRefusedWorktreeRefreshKeepsTheDocumentsItWouldPrune: a --worktree
// refresh refused because the tree changed while it ran keeps the previous
// manifest, and with it the previous worktree hash. The prune used to run
// before that check, so a document the earlier seed copied, deleted when the
// refresh started and restored while it ran, was removed although the
// restored tree matched the saved hash: the next refresh skipped the reseed
// and the document stayed missing from search.
func TestRefusedWorktreeRefreshKeepsTheDocumentsItWouldPrune(t *testing.T) {
	draft := map[string]string{"docs/drafts/draft.md": "# Draft\n\nAn untracked zebra pipeline note.\n"}
	brainDir, out, err := refreshAfterDeletingASeededDraft(t, draft, func(repoDir, _ string) {
		writeSeedPruneFiles(t, repoDir, draft)
	})
	if err == nil || !strings.Contains(err.Error(), "worktree_changed") {
		t.Fatalf("refresh = %v\n%s; want worktree_changed", err, out)
	}
	assertSeedDoc(t, brainDir, "docs/drafts/draft.md", true)
	if !seedPrunePending(brainDir) {
		t.Error("a refused refresh did not leave its prune marked pending")
	}
}

// TestFailedManifestWriteKeepsTheDocumentsItWouldPrune: a refresh whose
// manifest write fails keeps the previous manifest, like a refused one, so it
// must keep the documents that manifest describes too.
func TestFailedManifestWriteKeepsTheDocumentsItWouldPrune(t *testing.T) {
	draft := map[string]string{"docs/drafts/draft.md": "# Draft\n\nAn untracked zebra pipeline note.\n"}
	brainDir, out, err := refreshAfterDeletingASeededDraft(t, draft, func(_, brainDir string) {
		// The final worktree check is the last step before the manifest
		// write, so breaking the manifest here makes that write fail.
		writeSeedPruneFiles(t, brainDir, map[string]string{bmanifest.FileName: "{not json"})
	})
	if err == nil {
		t.Fatalf("refresh succeeded with a broken manifest:\n%s", out)
	}
	assertSeedDoc(t, brainDir, "docs/drafts/draft.md", true)
}

// refreshAfterDeletingASeededDraft seeds a repository's brain store with
// --worktree while draft is untracked in it, deletes the draft, and runs a
// --worktree refresh that calls act just before its final worktree check. By
// then the refresh has written its artifacts: the file index no longer lists
// the draft.
func refreshAfterDeletingASeededDraft(t *testing.T, draft map[string]string, act func(repoDir, brainDir string)) (string, string, error) {
	t.Helper()
	repoDir := seedPruneRepo(t, map[string]string{"README.md": "# readme\n"})
	writeSeedPruneFiles(t, repoDir, draft)
	store := newSeedPruneStore(t, repoDir)
	store.mustSeed("--worktree")
	assertSeedDoc(t, store.brainDir, "docs/drafts/draft.md", true)

	if err := os.RemoveAll(filepath.Join(repoDir, "docs")); err != nil {
		t.Fatal(err)
	}
	fileIndex := filepath.Join(store.brainDir, seedDirName, "file-index.json")
	runner := &seedStatusHookRunner{hook: func() bool {
		data, err := os.ReadFile(fileIndex)
		if err != nil || strings.Contains(string(data), "draft.md") {
			return false
		}
		act(repoDir, store.brainDir)
		return true
	}}
	opts := store.opts
	opts.Runner = runner
	out, err := execute(t, NewRootCommand(opts), "refresh", "seed", "--agent", "none", "--worktree", repoDir)
	if !runner.fired {
		t.Fatalf("the refresh never reached its final worktree check: %v\n%s", err, out)
	}
	return store.brainDir, out, err
}

// TestReadmeFailureAfterTheManifestLeavesThePrunePending: the README is
// written after the manifest, so a refresh whose README write fails has
// already saved a manifest that counts as current, without pruning. In the
// brain store the pending marker stays, so the old copy is not left behind
// for good, and the next refresh that gets through prunes it and clears the
// marker. That holds as well when an explicit --update --output names the
// brain store under another spelling: the ordinary refresh after it reads the
// same directory.
func TestReadmeFailureAfterTheManifestLeavesThePrunePending(t *testing.T) {
	t.Run("brain store", func(t *testing.T) {
		readmeFailureLeavesThePrunePending(t, false)
	})
	t.Run("explicit output naming the brain store", func(t *testing.T) {
		readmeFailureLeavesThePrunePending(t, true)
	})
}

func readmeFailureLeavesThePrunePending(t *testing.T, explicit bool) {
	t.Helper()
	repoDir := seedPruneRepo(t, map[string]string{
		"README.md":   "# readme\n",
		"docs/old.md": "# Old guide\n",
	})
	opts, brainDir := seedPruneBrainStore(t, repoDir)
	ordinary := []string{"refresh", "seed", "--agent", "none"}
	args := ordinary
	if explicit {
		if err := os.MkdirAll(brainDir, 0o700); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(filepath.Dir(brainDir), alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		args = append(slices.Clone(ordinary), "--update", "--output", filepath.Join(alias, filepath.Base(brainDir)))
	}
	seedWith := func(argv []string) error {
		t.Helper()
		out, err := execute(t, NewRootCommand(opts), append(slices.Clone(argv), repoDir)...)
		if err != nil {
			t.Logf("seed: %v\n%s", err, out)
		}
		return err
	}
	seed := func() error {
		t.Helper()
		return seedWith(args)
	}
	if err := seed(); err != nil {
		t.Fatal(err)
	}
	assertSeedDoc(t, brainDir, "docs/old.md", true)
	if seedPrunePending(brainDir) {
		t.Fatal("a seed that finished left its prune marked pending")
	}
	gitAt(t, repoDir, "rm", "-q", "docs/old.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "drop old doc")
	readme := filepath.Join(brainDir, exportReadmeFileName)
	if err := os.Remove(readme); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(readme, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := seed(); err == nil {
		t.Fatal("refresh succeeded with a README it cannot write")
	}
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		t.Fatal(err)
	}
	if head := strings.TrimSpace(string(clibase.GitOutput(context.Background(), ExecRunner{}, repoDir, "rev-parse", "HEAD"))); manifest.Sources == nil || manifest.Sources.Seed == nil || manifest.Sources.Seed.Commit != head {
		t.Fatalf("the manifest was not saved before the README failed: %+v", manifest.Sources)
	}
	if !seedPrunePending(brainDir) {
		t.Error("the prune that did not run is not marked pending")
	}

	if err := os.Remove(readme); err != nil {
		t.Fatal(err)
	}
	if err := seedWith(ordinary); err != nil {
		t.Fatal(err)
	}
	assertSeedDoc(t, brainDir, "docs/old.md", false)
	if seedPrunePending(brainDir) {
		t.Error("the prune is still marked pending after a refresh finished it")
	}
}

// TestAnExplicitOutputNamingTheBrainStoreWaitsForItsWriteLock: a seed whose
// --output names the brain store prunes the store's documents, so it waits for
// the store's write lock as an ordinary seed does. It used to prune while
// another writer held the lock.
func TestAnExplicitOutputNamingTheBrainStoreWaitsForItsWriteLock(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{
		"README.md":   "# readme\n",
		"docs/old.md": "# Old guide\n",
	})
	opts, brainDir := seedPruneBrainStore(t, repoDir)
	seed := func(args ...string) error {
		argv := append([]string{"refresh", "seed", "--agent", "none"}, args...)
		out, err := execute(t, NewRootCommand(opts), append(argv, repoDir)...)
		if err != nil {
			t.Logf("seed: %v\n%s", err, out)
		}
		return err
	}
	if err := seed(); err != nil {
		t.Fatal(err)
	}
	assertSeedDoc(t, brainDir, "docs/old.md", true)
	gitAt(t, repoDir, "rm", "-q", "docs/old.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "drop old doc")
	assertSeedWaitsForWriteLock(t, brainDir, "docs/old.md", func() error {
		return seed("--update", "--output", brainDir)
	})
}

// assertSeedWaitsForWriteLock runs seed while another writer holds the write
// lock of outputDir, and checks that it prunes doc only once the lock is free.
func assertSeedWaitsForWriteLock(t *testing.T, outputDir, doc string, seed func() error) {
	t.Helper()
	unlock, err := brainstore.AcquireBrainWriteLockContext(context.Background(), outputDir)
	if err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- seed() }()
	select {
	case err := <-done:
		t.Fatalf("the seed finished while another writer held the write lock: %v", err)
	case <-time.After(time.Second):
	}
	assertSeedDoc(t, outputDir, doc, true)
	unlock()
	locked = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the seed did not finish once the write lock was released")
	}
	assertSeedDoc(t, outputDir, doc, false)
}

// TestRefreshReseedsWhileAPruneIsPending: a current manifest is no reason to
// skip the seed while its prune is marked pending.
func TestRefreshReseedsWhileAPruneIsPending(t *testing.T) {
	opts, brainDir := refreshFailureFixture(t)
	if err := os.WriteFile(filepath.Join(brainDir, filepath.FromSlash(seedPrunePendingPath)), []byte(seedPrunePendingText), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := runRefresh(context.Background(), cmd, opts, refreshCommandOptions{
		outputDir: defaultExportDir, checkpointLimit: defaultCheckpointLimit,
		entireBinary: "entire-test", graphBinary: "entire", scope: exportScopeAll,
		skipSessions: true,
		seed:         seedCommandOptions{agent: "none", agentTimeoutAction: "keep-quick", format: "markdown+json", maxFileBytes: defaultSeedMaxFileBytes, maxFiles: defaultSeedMaxFiles},
	}); err != nil {
		t.Fatalf("refresh: %v\n%s", err, out.String())
	}
	if seedPrunePending(brainDir) {
		t.Errorf("refresh skipped the seed although its prune was marked pending:\n%s", out.String())
	}
}

// TestPruneWarningsReachTheManifestAndRisks: the prune runs after the
// manifest and seed/risks.md are written, so what it could not remove is
// recorded by writing both again.
func TestPruneWarningsReachTheManifestAndRisks(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{"README.md": "# readme\n"})
	store := newSeedPruneStore(t, repoDir)
	store.mustSeed()
	outside := filepath.Join(t.TempDir(), "secret.md")
	writeSeedPruneFiles(t, filepath.Dir(outside), map[string]string{"secret.md": "outside\n"})
	if err := os.Symlink(outside, filepath.Join(store.brainDir, seedDirName, seedDocsDirName, "link.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store.mustSeed()
	assertSeedWarns(t, store.brainDir, "seed/docs/link.md")
	risks, err := os.ReadFile(filepath.Join(store.brainDir, seedDirName, "risks.md"))
	if err != nil || !strings.Contains(string(risks), "seed/docs/link.md") {
		t.Errorf("the symlink the prune left is not in seed/risks.md: %v\n%s", err, risks)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("the symlink's target outside the brain was touched: %v", err)
	}
}

// seedStatusHookRunner runs git for real, calling hook before each git status
// until it reports that it acted.
type seedStatusHookRunner struct {
	ExecRunner
	hook  func() bool
	fired bool
}

func (r *seedStatusHookRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, []byte, error) {
	if !r.fired && name == "git" && len(args) > 0 && args[0] == "status" {
		r.fired = r.hook()
	}
	return r.ExecRunner.Run(ctx, dir, name, args...)
}

// TestUpdateIntoTheRepositoryKeepsItsOwnSeedDocs: --update skips the output
// checks a fresh or --force seed makes, so it can seed into the repository
// itself once the repository holds a brain's manifest (the --update output
// gate, issue #637). Its own files under seed/docs are not this seed's to
// prune.
func TestUpdateIntoTheRepositoryKeepsItsOwnSeedDocs(t *testing.T) {
	repoDir := seedPruneRepo(t, map[string]string{
		"seed/docs/README.md": "# tracked\n",
		seedPrunePendingPath:  "a tracked file that only shares the marker's name\n",
	})
	brain := seedPruneOutput(t, repoDir, nil)
	manifest, err := os.ReadFile(filepath.Join(brain, bmanifest.FileName))
	if err != nil {
		t.Fatal(err)
	}
	writeSeedPruneFiles(t, repoDir, map[string]string{bmanifest.FileName: string(manifest)})
	gitAt(t, repoDir, "add", bmanifest.FileName)
	gitAt(t, repoDir, "commit", "-q", "-m", "keep a brain manifest")
	seedPruneRun(t, repoDir, repoDir, "--update")
	got, err := os.ReadFile(filepath.Join(repoDir, "seed", "docs", "README.md"))
	if err != nil || string(got) != "# tracked\n" {
		t.Errorf("the repository's own seed/docs/README.md = %q, %v; want it untouched", got, err)
	}
	// The pending marker is the brain store's alone.
	got, err = os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(seedPrunePendingPath)))
	if err != nil || string(got) != "a tracked file that only shares the marker's name\n" {
		t.Errorf("the repository's own %s = %q, %v; want it untouched", seedPrunePendingPath, got, err)
	}
}

// TestAPruneThatCouldNotRemoveADocumentStaysPending: a removal that fails
// for a reason that may pass keeps the brain store's pending marker, so the
// next refresh reseeds and removes the document once the cause is put right.
func TestAPruneThatCouldNotRemoveADocumentStaysPending(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only directory semantics are not portable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	repoDir := seedPruneRepo(t, map[string]string{
		"README.md":       "# readme\n",
		"docs/old/old.md": "# Old guide\n\nDeploy with the retired zebra pipeline.\n",
		"docs/gone.md":    "# Gone\n",
	})
	store := newSeedPruneStore(t, repoDir)
	store.mustSeed()
	assertSeedDoc(t, store.brainDir, "docs/old/old.md", true)
	gitAt(t, repoDir, "rm", "-q", "docs/old/old.md", "docs/gone.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "drop old docs")
	locked := filepath.Join(store.brainDir, seedDirName, seedDocsDirName, "docs", "old")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	store.mustSeed()
	assertSeedDoc(t, store.brainDir, "docs/old/old.md", true)
	assertSeedDoc(t, store.brainDir, "docs/gone.md", false)
	if !seedPrunePending(store.brainDir) {
		t.Fatal("a prune that could not remove a document did not stay pending")
	}

	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	store.mustSeed()
	assertSeedDoc(t, store.brainDir, "docs/old/old.md", false)
	assertDocIndexLacks(t, store.brainDir, "zebra pipeline")
	if seedPrunePending(store.brainDir) {
		t.Error("the prune is still marked pending after a seed finished it")
	}
}

// TestAnIdentityThatCannotBeCheckedAsksForARetry: a written name whose
// identity cannot be read may be another spelling of a listed file, so the
// matcher does not take that file for it, and the prune asks for a retry.
func TestAnIdentityThatCannotBeCheckedAsksForARetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod directory search semantics are not portable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root searches a directory without permission")
	}
	outputDir := t.TempDir()
	writeSeedPruneFiles(t, outputDir, map[string]string{"seed/docs/Docs/guide.md": "# Guide\n"})
	hidden := filepath.Join(outputDir, "seed", "docs", "Docs")
	if err := os.Chmod(hidden, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o700) })

	prune := &seedDocsPrune{scan: &seedScanResult{}, uncheckedSeen: map[string]bool{}}
	matches := seedDocsMatcher(outputDir, map[string]bool{"seed/docs/Docs/guide.md": true}, prune.uncheckedIdentity)
	if matches("seed/docs/docs/guide.md") {
		t.Error("a name whose identity could not be read matched another spelling")
	}
	if !prune.retry || len(prune.scan.Warnings) != 1 || !strings.Contains(prune.scan.Warnings[0], "old seed document not checked") {
		t.Errorf("retry = %v, warnings %q; want a retry and one warning", prune.retry, prune.scan.Warnings)
	}
}

// TestBrainStoreSeedThatCannotMarkItsPruneCopiesNothing: the brain store's
// pending marker goes down before any copy, so a seed that cannot write it
// copies nothing.
func TestBrainStoreSeedThatCannotMarkItsPruneCopiesNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only directory semantics are not portable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes a directory without permission")
	}
	repoDir := seedPruneRepo(t, map[string]string{"README.md": "# readme\n"})
	opts, brainDir := seedPruneBrainStore(t, repoDir)
	if out, err := execute(t, NewRootCommand(opts), "refresh", "seed", "--agent", "none", repoDir); err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}
	writeSeedPruneFiles(t, repoDir, map[string]string{"docs/new.md": "# New\n\nThe zebra pipeline.\n"})
	gitAt(t, repoDir, "add", "docs/new.md")
	gitAt(t, repoDir, "commit", "-q", "-m", "add new doc")
	seedDir := filepath.Join(brainDir, seedDirName)
	if err := os.Chmod(seedDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(seedDir, 0o700) })

	if out, err := execute(t, NewRootCommand(opts), "refresh", "seed", "--agent", "none", repoDir); err == nil {
		t.Fatalf("the seed wrote into a read-only seed directory:\n%s", out)
	}
	assertSeedDoc(t, brainDir, "docs/new.md", false)
	assertSeedDoc(t, brainDir, "README.md", true)
}

func TestAPruneWithNoSeedDocsIsDone(t *testing.T) {
	t.Parallel()
	for _, inBrainStore := range []bool{true, false} {
		outputDir := t.TempDir()
		scan := &seedScanResult{RepoDir: t.TempDir(), writtenDocs: map[string]bool{}}
		if retry := pruneSeedDocs(outputDir, scan, inBrainStore); retry || len(scan.Warnings) > 0 {
			t.Errorf("brain store %v: prune with no seed/docs: retry = %v, warnings = %q", inBrainStore, retry, scan.Warnings)
		}
	}
}

// TestPruneRetriesWhenItCannotCheckSeedDocs: a filesystem error while
// checking the seed/docs path, unlike a symlink there, may pass, so the prune
// asks for a retry. Root reads any directory, and Windows does not stop it.
func TestPruneRetriesWhenItCannotCheckSeedDocs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only directory semantics are not portable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permission")
	}
	t.Parallel()
	outputDir := t.TempDir()
	writeSeedPruneFiles(t, outputDir, map[string]string{"seed/docs/old.md": "# Old\n"})
	seedDir := filepath.Join(outputDir, seedDirName)
	if err := os.Chmod(seedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(seedDir, 0o700) })
	scan := &seedScanResult{writtenDocs: map[string]bool{}}
	if !pruneSeedDocs(outputDir, scan, true) {
		t.Errorf("a prune that could not check seed/docs did not ask for a retry: %q", scan.Warnings)
	}
}

// TestAMarkerThatCannotBeCheckedCountsAsPending: when seed/ cannot be read,
// the pending marker in it cannot be ruled out, so refresh reseeds.
func TestAMarkerThatCannotBeCheckedCountsAsPending(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod read-only directory semantics are not portable on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permission")
	}
	t.Parallel()
	brainDir := t.TempDir()
	if seedPrunePending(brainDir) {
		t.Error("a brain with no marker counts as pending")
	}
	writeSeedPruneFiles(t, brainDir, map[string]string{"seed/docs/old.md": "# Old\n"})
	seedDir := filepath.Join(brainDir, seedDirName)
	if err := os.Chmod(seedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(seedDir, 0o700) })
	if !seedPrunePending(brainDir) {
		t.Error("a marker that cannot be checked does not count as pending")
	}
}

// TestSeedDocsOverlapRepositoryComparesDirectoriesNotSpellings: the overlap
// check holds for a seed/docs reached through a symlink into the repository,
// and, where the filesystem folds case, for a repository spelled in another
// case.
func TestSeedDocsOverlapRepositoryComparesDirectoriesNotSpellings(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repoDir := filepath.Join(base, "Repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "brain")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	docs := func(outputDir string) string { return filepath.Join(outputDir, seedDirName, seedDocsDirName) }
	if !seedDocsOverlapRepository(docs(repoDir), repoDir) {
		t.Error("seed/docs inside the repository is not an overlap")
	}
	if seedDocsOverlapRepository(docs(elsewhere), repoDir) {
		t.Error("seed/docs outside the repository is an overlap")
	}
	if seedDocsOverlapRepository(docs(repoDir), "") {
		t.Error("no repository is an overlap")
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(repoDir, "sub"), link); err == nil {
		if !seedDocsOverlapRepository(docs(link), repoDir) {
			t.Error("seed/docs reached through a symlink into the repository is not an overlap")
		}
	}
	lower := filepath.Join(base, "repo")
	if _, err := os.Stat(lower); err != nil {
		t.Log("filesystem is case-sensitive; the other-case spelling is not checked")
		return
	}
	if !seedDocsOverlapRepository(docs(lower), repoDir) {
		t.Error("seed/docs under the repository spelled in another case is not an overlap")
	}
}

// TestSeedDocThatCannotBeReadIsDroppedNotSilentlySkipped: a document whose
// source read fails is reported and taken out of the file index and the
// seed's documents, so the prune that removes its earlier copy never leaves it
// recorded as seeded with nothing on disk. The source is a directory: it
// passes the path checks before the read, as a missing file would not, and
// the regular-file read then refuses it.
func TestSeedDocThatCannotBeReadIsDroppedNotSilentlySkipped(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "docs", "gone.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	outputDir := t.TempDir()
	writeSeedPruneFiles(t, outputDir, map[string]string{"seed/docs/docs/gone.md": "# earlier copy\n"})
	scan := writeAndPruneSeedDoc(t, repoDir, outputDir, "docs/gone.md")
	if scan.Docs[0].SeedPath != "" {
		t.Errorf("an unreadable document kept its seed path %q", scan.Docs[0].SeedPath)
	}
	if scan.Files[0].Included {
		t.Errorf("an unreadable document is still in the file index as included: %+v", scan.Files[0])
	}
	if !strings.Contains(strings.Join(scan.Warnings, "\n"), "document not indexed: docs/gone.md: not read:") {
		t.Errorf("the unreadable document is not reported: %q", scan.Warnings)
	}
	assertSeedDoc(t, outputDir, "docs/gone.md", false)
}

// TestPruneSeedDocsKeepsADocumentRenamedOnlyInCase runs where the filesystem
// folds case (macOS and Windows by default): the old copy and the new name are
// one file there, and the prune must not delete the document it just wrote.
func TestPruneSeedDocsKeepsADocumentRenamedOnlyInCase(t *testing.T) {
	probe := t.TempDir()
	if err := os.WriteFile(filepath.Join(probe, "case"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(probe, "CASE")); err != nil {
		t.Skip("filesystem is case-sensitive")
	}
	repoDir := t.TempDir()
	outputDir := t.TempDir()
	writeSeedPruneFiles(t, repoDir, map[string]string{"docs/guide.md": "# renamed guide\n"})
	writeSeedPruneFiles(t, outputDir, map[string]string{"seed/docs/docs/Guide.md": "# old spelling\n"})
	scan := writeAndPruneSeedDoc(t, repoDir, outputDir, "docs/guide.md")
	got, err := os.ReadFile(filepath.Join(outputDir, "seed", "docs", "docs", "guide.md"))
	if err != nil || string(got) != "# renamed guide\n" {
		t.Errorf("the document written under its new spelling = %q, %v; want the renamed guide", got, err)
	}
	if len(scan.Warnings) > 0 {
		t.Errorf("warnings = %q, want none", scan.Warnings)
	}
}

func TestPruneSeedDocsLeavesWhatItCannotSafelyRemove(t *testing.T) {
	t.Run("entries", func(t *testing.T) {
		outputDir := t.TempDir()
		docs := filepath.Join(outputDir, seedDirName, seedDocsDirName)
		writeSeedPruneFiles(t, docs, map[string]string{
			"guide.md":     "# Guide\n",
			"stale/old.md": "# Old\n",
		})
		aliased := os.Link(filepath.Join(docs, "guide.md"), filepath.Join(docs, "Guide.md")) == nil
		outside := filepath.Join(t.TempDir(), "secret.md")
		writeSeedPruneFiles(t, filepath.Dir(outside), map[string]string{"secret.md": "outside\n"})
		linked := os.Symlink(outside, filepath.Join(docs, "link.md")) == nil

		scan := &seedScanResult{writtenDocs: map[string]bool{"seed/docs/guide.md": true}}
		if pruneSeedDocs(outputDir, scan, true) {
			t.Error("a prune that left only what it refuses by design asked for a retry")
		}

		assertSeedDoc(t, outputDir, "guide.md", true)
		assertSeedDoc(t, outputDir, "stale/old.md", false)
		assertSeedDoc(t, outputDir, "stale", false)
		if aliased {
			assertSeedDoc(t, outputDir, "Guide.md", true)
		}
		if linked {
			assertSeedDoc(t, outputDir, "link.md", true)
			if !strings.Contains(strings.Join(scan.Warnings, "\n"), "seed/docs/link.md") {
				t.Errorf("the symlink that was left is not reported: %q", scan.Warnings)
			}
		}
		if _, err := os.Stat(outside); err != nil {
			t.Errorf("the symlink's target outside the brain was touched: %v", err)
		}
	})
	t.Run("second name that lowercasing does not match", func(t *testing.T) {
		// What APFS gives a directory renamed from Σ to ς: one directory,
		// listed under its old spelling, while strings.ToLower maps Σ to σ.
		outputDir := t.TempDir()
		docs := filepath.Join(outputDir, seedDirName, seedDocsDirName)
		writeSeedPruneFiles(t, docs, map[string]string{"ς/guide.md": "# Guide\n"})
		if err := os.MkdirAll(filepath.Join(docs, "Σ"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(docs, "ς", "guide.md"), filepath.Join(docs, "Σ", "guide.md")); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
		scan := &seedScanResult{writtenDocs: map[string]bool{"seed/docs/ς/guide.md": true}}
		pruneSeedDocs(outputDir, scan, true)
		assertSeedDoc(t, outputDir, "ς/guide.md", true)
		assertSeedDoc(t, outputDir, "Σ/guide.md", true)
	})
	t.Run("symlinked seed directory", func(t *testing.T) {
		outputDir := t.TempDir()
		elsewhere := t.TempDir()
		writeSeedPruneFiles(t, elsewhere, map[string]string{"docs/old.md": "# Old\n"})
		if err := os.Symlink(elsewhere, filepath.Join(outputDir, seedDirName)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		scan := &seedScanResult{writtenDocs: map[string]bool{}}
		pruneSeedDocs(outputDir, scan, true)
		if _, err := os.Stat(filepath.Join(elsewhere, "docs", "old.md")); err != nil {
			t.Errorf("a file behind a symlinked seed directory was removed: %v", err)
		}
		if len(scan.Warnings) == 0 {
			t.Error("a symlinked seed directory was skipped without a warning")
		}
	})
}
