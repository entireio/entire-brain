package cli

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/entireio/entire-brain/internal/cli/command/viz"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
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
	if err := os.WriteFile(path, []byte(`{"checkpoint_ids":["bbb222bbb222","invalid"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := load(); len(got) != 1 || !got["bbb222bbb222"] {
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
