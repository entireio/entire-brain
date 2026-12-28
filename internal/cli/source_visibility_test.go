package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/entireio/entire-brain/internal/cli/command/viz"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestSourceVisibilityFollowsSessionAcrossCheckpoints(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	other := exportSession{SessionID: "other", Branch: "main", TranscriptPath: "sessions/main/other.jsonl", CreatedAt: f.now}
	recovered := exportSession{SessionID: "recover", Branch: "main", LatestCheckpoint: "ccc333ccc333", TranscriptPath: "sessions/main/new.jsonl", CreatedAt: f.now}
	rec := hostedSyncAnchoredFact("zephyr recovery", f.now, factAnchor{SessionID: recovered.SessionID, CheckpointID: "bbb222bbb222", Transcript: "sessions/main/old.jsonl"})
	peer := hostedSyncAnchoredFact("zephyr independent", f.now, factAnchor{SessionID: other.SessionID, Transcript: other.TranscriptPath})
	rec.Origin, peer.Origin = factstore.OriginDistilled, factstore.OriginDistilled
	f.writeSessions(t, []exportSession{other})
	f.writeFacts(t, "main", []factRecord{rec, peer})
	check := func(want bool) {
		t.Helper()
		assertView := func(name, out string) {
			t.Helper()
			if strings.Contains(out, rec.Text) != want || !strings.Contains(out, peer.Text) {
				t.Errorf("%s: want recovered=%t and independent=true: %s", name, want, out)
			}
		}
		for _, args := range [][]string{
			{"recall", "zephyr", "--all", "--no-global", "--json"},
			{"query", "zephyr", "--keyword", "--source", "fact", "--json"},
		} {
			out, err := execute(t, NewRootCommand(f.opts), args...)
			if err != nil {
				t.Fatalf("%v: %v: %s", args, err, out)
			}
			assertView(args[0], out)
		}
		found, missing, err := getUnifiedBatch(f.repoDir, f.brainDir, "main", []string{rec.ID, peer.ID})
		if err != nil || len(found)+len(missing) != 2 || (len(found) == 2) != want || (!want && missing[0] != rec.ID) {
			t.Errorf("get: found=%v missing=%v err=%v", found, missing, err)
		}
		w := httptest.NewRecorder()
		server := viz.Server{BrainDir: f.brainDir}
		server.HandleFacts(w, httptest.NewRequest("GET", "/api/facts", nil))
		assertView("viz", w.Body.String())
	}
	check(false)
	// A write while hidden must retain the original record and its source.
	if out, err := execute(t, NewRootCommand(f.opts), "remember", "--branch", "main", "--path", rec.Paths[0], "another decision"); err != nil {
		t.Fatalf("remember: %v, %s", err, out)
	}
	f.writeSessions(t, []exportSession{other, recovered})
	check(true)
}

func TestDeletedCheckpointIDsRequireLocalEvidence(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	f.runner.responses[fakeCommandKey("git", "rev-parse", "--git-common-dir")] = fakeCommandResponse{stdout: "common\n"}
	dir := filepath.Join(f.repoDir, "common")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "entire-deleted-checkpoints.json")
	load := func() map[string]bool { return deletedCheckpointIDs(t.Context(), f.opts.Runner, f.repoDir) }
	if len(load()) != 0 {
		t.Fatal("missing file confirmed deletion")
	}
	if err := os.WriteFile(path, []byte(`{"checkpoint_ids":["bbb222bbb222"]`), 0600); err != nil {
		t.Fatal(err)
	}
	if len(load()) != 0 {
		t.Fatal("invalid JSON confirmed deletion")
	}
	if err := os.WriteFile(path, []byte(`{"checkpoint_ids":["bbb222bbb222","01ARZ3NDEKTSV4RRFFQ69G5FAV","invalid"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := load(); len(got) != 2 || !got["bbb222bbb222"] || !got["01ARZ3NDEKTSV4RRFFQ69G5FAV"] {
		t.Fatalf("unexpected deletion IDs: %v", got)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".old", path); err != nil {
		t.Fatal(err)
	}
	if len(load()) != 0 {
		t.Fatal("symlink confirmed deletion")
	}
}

func storedSessionMemory(t *testing.T, opts Options, dir string) factRecord {
	t.Helper()
	rec := hostedSyncAnchoredFact("private recovery example", opts.Now(), factAnchor{
		SessionID: "session-two", CheckpointID: unreadableRemoteID, Transcript: "sessions/main/two.jsonl",
	})
	rec.Origin = factstore.OriginDistilled
	if err := factstore.Write(dir, []factRecord{rec}); err != nil {
		t.Fatal(err)
	}
	if err := updateFactSourceManifest(dir, opts.Now()); err != nil {
		t.Fatal(err)
	}
	return rec
}

func checkSessionMemory(t *testing.T, dir string, rec factRecord, want bool) {
	t.Helper()
	raw, err := factstore.Load(dir)
	if err != nil || len(raw) != 1 || raw[0].ID != rec.ID {
		t.Fatalf("lost original memory: %v, %v", raw, err)
	}
	visible, err := factstore.LoadVisible(dir)
	if err != nil || (len(visible) == 1) != want {
		t.Fatalf("visible=%v, want %t, err=%v", visible, want, err)
	}
	if got := newSourceBacking(dir).publishable(rec); got != want {
		t.Fatalf("publishable=%t, want %t", got, want)
	}
}

func TestIncompleteDiscoveryCannotConfirmDeletion(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	rec := storedSessionMemory(t, opts, storage.BrainDir)
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = hostCLIFailure("Error: could not list checkpoints")
	runner.responses[fakeCommandKey("git", "rev-parse", "--git-common-dir")] = fakeCommandResponse{stdout: "common\n"}
	writeBundleTestFile(t, filepath.Join(repo, "common", "entire-deleted-checkpoints.json"), `{"checkpoint_ids":["bbb222bbb222"]}`)
	if !deletedCheckpointIDs(t.Context(), opts.Runner, repo)[unreadableRemoteID] {
		t.Fatal("fixture lacks deletion evidence")
	}
	cfg := defaultRefreshCommandOptions()
	cfg.bestEffort, cfg.semantic, cfg.statusAfter = true, false, false
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := runRefresh(t.Context(), cmd, opts, cfg); err != nil {
		t.Fatalf("refresh: %v, %s", err, out.String())
	}
	ids := manifestSessionIDs(t, storage.BrainDir)
	if !ids["session-one"] || ids["session-two"] {
		t.Fatalf("expected local-only fallback, got %v", ids)
	}
	checkSessionMemory(t, storage.BrainDir, rec, false)
}

func TestAllUnreadableHidesMemoryUntilRecovery(t *testing.T) {
	opts, repo, storage, runner := publishBothThenLoseOne(t)
	dir := storage.BrainDir
	rec := storedSessionMemory(t, opts, dir)
	checkSessionMemory(t, dir, rec, true)
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[{"checkpoint_id":"bbb222bbb222","is_logs_only":true}]`}
	runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", v1MainRef, v1OriginRef)] = fakeCommandResponse{}
	setLocalCheckpoints(runner, nil)
	refresh := func() error {
		_, err := execute(t, NewRootCommand(opts), "refresh", "sessions", "--entire-binary", "entire")
		return err
	}
	if err := refresh(); !errors.Is(err, errCheckpointsUnreadable) {
		t.Fatalf("expected all reads to fail, got %v", err)
	}
	if !manifestSessionIDs(t, dir)["session-two"] {
		t.Fatal("fixture must retain the previous manifest")
	}
	checkSessionMemory(t, dir, rec, false)
	runner.responses[unreadableExplainKey()] = hostCLIFailure("ssh: Could not resolve hostname github.com")
	if err := refresh(); err == nil {
		t.Fatal("expected retry to fail")
	}
	checkSessionMemory(t, dir, rec, false)
	runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", v1MainRef, v1OriginRef)] = fakeCommandResponse{stdout: v1MainRef + "\n"}
	setLocalCheckpoints(runner, map[string]string{unreadableRemoteID: "session-two"})
	setUnreadableFingerprint(runner, repo, "tip-3")
	runner.responses[fakeRoutedCheckpointListKey("entire", true)] = fakeCommandResponse{stdout: `[{"checkpoint_id":"bbb222bbb222","is_logs_only":true,"session_ids":["session-two"]}]`}
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, dir, rec, true)
}

func TestPartialExportsPreserveMissingSources(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	other := exportSession{SessionID: "other", Branch: "main", LatestCheckpoint: unreadableLocalID, CreatedAt: f.now}
	f.writeSessions(t, []exportSession{other})
	rec := storedSessionMemory(t, f.opts, f.brainDir)
	checkSessionMemory(t, f.brainDir, rec, false)
	m := exportManifest{GeneratedAt: f.now, Scope: exportScopeAll, CheckpointLimit: 1, Sessions: []exportSession{other}}
	for range 2 {
		if err := writeBrainSessionSource(f.brainDir, f.storage.Key, m); err != nil {
			t.Fatal(err)
		}
		checkSessionMemory(t, f.brainDir, rec, false)
	}
	m.Sessions = []exportSession{{SessionID: "session-two", Branch: "main", LatestCheckpoint: readableRemoteID, CreatedAt: f.now}}
	if err := writeBrainSessionSource(f.brainDir, f.storage.Key, m); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, f.brainDir, rec, true)
}

func TestBundleExcludesHiddenMemories(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	f.writeSessions(t, []exportSession{{SessionID: "other", Branch: "main", CreatedAt: f.now}})
	hidden := storedSessionMemory(t, f.opts, f.brainDir)
	visible := hostedSyncAnchoredFact("public decision", f.now)
	for _, mixed := range []bool{false, true} {
		if mixed {
			f.writeFacts(t, "main", []factRecord{hidden, visible})
		}
		for _, sessions := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "brain.tar")
			if err := runSemanticBundleExport(t.Context(), &cobra.Command{}, f.opts, path, sessions); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte(hidden.Text)) || bytes.Contains(data, []byte(visible.Text)) != mixed {
				t.Fatalf("incorrect memory contents, mixed=%t sessions=%t", mixed, sessions)
			}
			source := bundleTestManifest(t, path).Sources.Facts
			if !mixed && source != nil || mixed && (source == nil || source.Facts != 1 || source.Distilled != 0 || source.Authored != 1) {
				t.Fatalf("unexpected bundled source: %+v", source)
			}
			if mixed {
				target := f.opts
				target.Env.PluginDataDir = t.TempDir()
				if err := runSemanticBundleImport(t.Context(), &cobra.Command{}, target, path, bundleSHA256(t, path), false); err != nil {
					t.Fatal(err)
				}
				storage, err := repoStoragePaths(t.Context(), target.Runner, target.Env, f.repoDir)
				if err != nil {
					t.Fatal(err)
				}
				imported, err := factstore.Load(storage.BrainDir)
				if err != nil || len(imported) != 1 || imported[0].ID != visible.ID {
					t.Fatalf("unexpected imported memories: %v %v", imported, err)
				}
			}
		}
		raw, err := factstore.Load(f.brainDir)
		if err != nil || len(raw) == 0 || (len(raw) == 2) != mixed {
			t.Fatalf("export changed local memories: %v %v", raw, err)
		}
	}
}

func TestAlternateCheckpointCanServeAnUnreadableSession(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	f.writeSessions(t, []exportSession{{SessionID: "session-two", Branch: "main", LatestCheckpoint: readableRemoteID, CreatedAt: f.now}})
	rec := storedSessionMemory(t, f.opts, f.brainDir)
	ledger := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{
		unreadableRemoteID: {Sessions: []bmanifest.UnavailableSession{{SessionID: "session-two", Branch: "main"}}},
	}}
	if err := saveUnreadableCheckpoints(t.Context(), f.brainDir, ledger); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, f.brainDir, rec, true)
}

func TestRetryClearsOnlyPublishedSessions(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	f.writeSessions(t, []exportSession{{SessionID: "session-two", Branch: "main", LatestCheckpoint: unreadableRemoteID, CreatedAt: f.now}})
	rec := storedSessionMemory(t, f.opts, f.brainDir)
	missing := bmanifest.UnavailableSession{SessionID: "still-missing", Branch: "main"}
	ledger := unreadableCheckpoints{Version: unreadableCheckpointsVersion, Checkpoints: map[string]unreadableCheckpointRecord{
		unreadableRemoteID: {Retry: true, Sessions: []bmanifest.UnavailableSession{{SessionID: "session-two", Branch: "main"}, missing}},
	}}
	if err := saveUnreadableCheckpoints(t.Context(), f.brainDir, ledger); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, f.brainDir, rec, false)
	state := unreadableCheckpointState{brainDir: f.brainDir, recorded: ledger}
	if err := state.commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkSessionMemory(t, f.brainDir, rec, true)
	pending := loadUnreadableCheckpoints(f.brainDir).Checkpoints[unreadableRemoteID].Sessions
	if len(pending) != 1 || pending[0] != missing {
		t.Fatalf("unexpected pending sessions: %v", pending)
	}
}

func TestBundleFiltersLegacyMemoriesAndSkipsDerivedFiles(t *testing.T) {
	f, _ := newHostedSyncCmdFixture(t, &hostedFake{})
	f.writeSessions(t, []exportSession{{SessionID: "other", Branch: "main", CreatedAt: f.now}})
	hidden := storedSessionMemory(t, f.opts, f.brainDir)
	visible := hostedSyncAnchoredFact("legacy decision", f.now)
	legacy := new(bytes.Buffer)
	for _, rec := range []factRecord{hidden, visible} {
		if err := json.NewEncoder(legacy).Encode(rec); err != nil {
			t.Fatal(err)
		}
	}
	for _, flat := range []bool{true, false} {
		if !flat {
			if err := os.Remove(filepath.Join(f.brainDir, factstore.RepositoryPath)); err != nil {
				t.Fatal(err)
			}
		}
		f.writeBrainFile(t, "facts/main-0000/facts.ndjson", legacy.String())
		f.writeBrainFile(t, "facts/outline.md", hidden.Text)
		path := filepath.Join(t.TempDir(), "brain.tar")
		if err := runSemanticBundleExport(t.Context(), &cobra.Command{}, f.opts, path, false); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte(hidden.Text)) || !bytes.Contains(data, []byte(visible.Text)) {
			t.Fatalf("incorrect legacy bundle contents, flat=%t, err=%v", flat, err)
		}
	}
}
