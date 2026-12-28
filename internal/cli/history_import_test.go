package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// Exercise checkpoint metadata decoding, branch selection and the on-disk
// manifest together.
func singleImportRow(t *testing.T, dir, id, branch, body string, at time.Time) exportSession {
	t.Helper()
	data := fmt.Sprintf(`{"session_id":"s1","checkpoint_id":%q,"branch":%q,"created_at":%q}`, id, branch, at.Format(time.RFC3339))
	var meta checkpointExportSession
	if err := json.Unmarshal([]byte(data), &meta); err != nil {
		t.Fatal(err)
	}
	selected := map[string]selectedSession{}
	addSnapshotSession(selected, id, 0, "full.jsonl", "transcript.jsonl", meta, "", checkpointBranchDestinations{})
	row := flattenSessions(selected)[0]
	row.TranscriptPath = "sessions/" + id + "/s1.jsonl"
	p := filepath.Join(dir, row.TranscriptPath)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return row
}

func publishSingleImportRows(t *testing.T, dir, mode string, rows ...exportSession) {
	t.Helper()
	now := rows[len(rows)-1].CreatedAt
	manifest := exportManifest{
		SchemaVersion: bmanifest.SchemaVersion, GeneratedAt: now, DefaultBranch: "main",
		Sources: &brainSources{Sessions: &sessionSourceManifest{
			GeneratedAt: now, DefaultBranch: "main", TranscriptMode: mode, Sessions: rows,
		}},
	}
	if err := writeBrainManifestAndReadme(dir, manifest); err != nil {
		t.Fatal(err)
	}
}

func TestInitialHistoryIsNotReopenedBySetup(t *testing.T) {
	f := newSetupTestFixture(t, "before")
	opts := defaultSetupOptions()
	opts.yes = true
	rec := &recordedSetup{agent: "codex"}
	runSetupForTest(t, f, opts, rec)
	if !strings.Contains(strings.Join(rec.spawned.Args, " "), "--setup-history") {
		t.Error("detached worker can read sessions created after setup")
	}
	f.writeSessions(t, "before", "live")
	runSetupForTest(t, f, opts, rec)
	if rec.spawnCalls != 1 {
		t.Fatalf("ordinary repeat setup launched %d imports", rec.spawnCalls)
	}
}
func TestHistorySelectionCountsUniqueSessions(t *testing.T) {
	f := newSetupTestFixture(t, "s1", "s1")
	if got := factsBackfillStatusForBrain(f.storage.BrainDir, nil); got.Sessions != 1 {
		t.Fatalf("duplicate exports count twice: %+v", got)
	}
}

func historyWorker(t *testing.T, f *setupTestFixture, opts distillCommandOptions, extract func(string) (string, error)) error {
	t.Helper()
	opts.setupHistory = true
	opts.agent, opts.agentCommand = "command", []string{"fake"}
	opts.concurrency, opts.timeout = 1, time.Minute
	opts.maxChunkBytes = defaultDistillChunkSize
	opts.run = func(_ context.Context, _ string, _ []string, input []byte, _ time.Duration) (string, error) {
		if strings.HasPrefix(string(input), "CANDIDATES") {
			return "", nil
		}
		return extract(string(input))
	}
	return runDistill(t.Context(), setupTestCommand(t, &bytes.Buffer{}, defaultSetupOptions()), f.opts, opts, f.repoDir)
}

func importState(t *testing.T, f *setupTestFixture) *historyImport {
	t.Helper()
	h, err := readHistoryImport(historyImportPath(f.storage))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// COR-2502: a long session appears under both the default and an empty
// branch. Each later checkpoint contains the same observation, reworded.
func TestHistoryImportLongSession(t *testing.T) {
	f := newSetupTestFixture(t)
	dir := f.storage.BrainDir
	old := singleImportRow(t, dir, "cp0", "", "original peer cell returns 404\n", setupTestNow)
	opts := defaultSetupOptions()
	opts.yes, opts.noDaemon = true, true
	rec := &recordedSetup{agent: "codex"}
	var inputs []string
	for i, hours := range []int{1, 12, 25, 33} {
		current := singleImportRow(t, dir, fmt.Sprintf("cp%d", i+1), "main", fmt.Sprintf("export %d peer cell returns 404\n", i+1), setupTestNow.Add(time.Duration(hours)*time.Hour))
		publishSingleImportRows(t, dir, "compact", current, old)
		runSetupForTest(t, f, opts, rec)
		// Even a replay of the detached command cannot open the import again.
		if err := historyWorker(t, f, distillCommandOptions{}, func(input string) (string, error) {
			inputs = append(inputs, input)
			return fmt.Sprintf("project.testing.cells\tA peer cell returns 404 for a missing run (wording %d).\n", len(inputs)), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	facts, err := factstore.Load(dir)
	if err != nil || len(facts) != 1 || rec.spawnCalls != 1 || len(inputs) != 1 || !strings.Contains(inputs[0], "export 1") || importState(t, f).status().Pending() != 0 {
		t.Fatalf("launches=%d inputs=%q facts=%d err=%v", rec.spawnCalls, inputs, len(facts), err)
	}
}

func TestHistoryImportResumeUsesOnlyOriginalSessions(t *testing.T) {
	f := newSetupTestFixture(t, "cached", "covered", "one", "two")
	f.markDistilled(t, "cached")
	ctx := t.Context()
	h, fresh, err := freezeHistory(ctx, f.storage, map[string]bool{coveredSessionKey("covered", "cp-covered"): true})
	if err != nil || !fresh || h.status().Pending() != 2 || h.Covered != 1 {
		t.Fatalf("freeze: %+v %v", h, err)
	}
	f.writeSessions(t, "cached", "covered", "one", "two", "live")
	var inputs []string
	run := func(dry bool) error {
		return historyWorker(t, f, distillCommandOptions{maxSessions: 1, dryRun: dry}, func(input string) (string, error) { inputs = append(inputs, input); return "", nil })
	}
	if err := run(true); err != nil || len(inputs) != 0 || len(importState(t, f).Pending) != 2 {
		t.Fatalf("preview: %q %v", inputs, err)
	}
	for i, want := range []string{"marker two", "marker one"} {
		if err := run(false); err != nil || len(inputs) != i+1 || !strings.Contains(inputs[i], want) || len(importState(t, f).Pending) != 1-i {
			t.Fatalf("pass %d: inputs=%q state=%+v err=%v", i, inputs, importState(t, f), err)
		}
	}
	if got := loadDistillCache(f.storage.BrainDir).Sessions[distillSessionCacheKey("main", "cached")]; got != "fingerprint-cached" {
		t.Fatalf("unrelated cache lost: %q", got)
	}
}

func TestHistoryImportDeclinedThenChanged(t *testing.T) {
	for _, id := range []string{"checkpoint", ""} {
		t.Run("source_"+id, func(t *testing.T) {
			f := newSetupTestFixture(t)
			dir := f.storage.BrainDir
			row := singleImportRow(t, dir, "before", "main", "earlier\n", setupTestNow)
			row.LatestCheckpoint = id
			publishSingleImportRows(t, dir, "compact", row)
			opts := defaultSetupOptions()
			opts.noBackfill, opts.noDaemon = true, true
			rec := &recordedSetup{agent: "codex"}
			runSetupForTest(t, f, opts, rec)
			if rec.spawnCalls != 0 || len(importState(t, f).Pending) != 1 {
				t.Fatal("decline did not preserve selection")
			}
			if id != "" {
				row.LatestCheckpoint = "replacement"
			}
			if err := os.WriteFile(filepath.Join(dir, row.TranscriptPath), []byte("new work\n"), 0600); err != nil {
				t.Fatal(err)
			}
			publishSingleImportRows(t, dir, "compact", row)
			opts.noBackfill, opts.yes = false, true
			runSetupForTest(t, f, opts, rec)
			if rec.spawnCalls != 0 {
				t.Fatal("ordinary setup resumed a declined import")
			}
			opts.backfill = true
			runSetupForTest(t, f, opts, rec)
			if rec.spawnCalls != 1 {
				t.Fatal("explicit resume did not run")
			}
			if err := historyWorker(t, f, distillCommandOptions{}, func(string) (string, error) { t.Error("read replacement"); return "", nil }); err != nil {
				t.Fatal(err)
			}
			if h := importState(t, f); h.Skipped != 1 || len(h.Pending) != 0 {
				t.Fatalf("state=%+v", h)
			}
		})
	}
}

func TestHistoryImportSkipsChangedTranscriptDuringPrefetch(t *testing.T) {
	f := newSetupTestFixture(t)
	dir := f.storage.BrainDir
	var rows []exportSession
	for i, id := range []string{"first", "second", "growing", "last"} {
		row := singleImportRow(t, dir, id, "", "marker "+id+"\n", setupTestNow.Add(-time.Duration(i)*time.Hour))
		row.SessionID, row.LatestCheckpoint = id, ""
		rows = append(rows, row)
	}
	publishSingleImportRows(t, dir, "compact", rows...)
	if _, _, err := freezeHistory(t.Context(), f.storage, nil); err != nil {
		t.Fatal(err)
	}
	var inputs []string
	err := historyWorker(t, f, distillCommandOptions{maxSessions: 3}, func(input string) (string, error) {
		// With one worker, prefetch holds only the first two transcripts.
		// Update the third after selection but before it can be read.
		if len(inputs) == 0 {
			if err := os.WriteFile(filepath.Join(dir, rows[2].TranscriptPath), []byte("new work\n"), 0600); err != nil {
				return "", err
			}
		}
		inputs = append(inputs, input)
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 3 || !strings.Contains(inputs[2], "marker last") || strings.Contains(strings.Join(inputs, " "), "new work") {
		t.Fatalf("changed input reached the agent or consumed the budget: %q", inputs)
	}
	h := importState(t, f)
	if h.Skipped != 1 || h.status().Distilled != 3 || len(h.Pending) != 0 {
		t.Fatalf("saved import state: %+v", h)
	}
	var status bytes.Buffer
	renderBrainOnboardingStatus(&status, &brainStatusOnboarding{Facts: h.status()}, setupTestNow, "entire brain")
	if !strings.Contains(status.String(), "1 skipped") || !strings.Contains(status.String(), "changed or went missing") {
		t.Fatalf("status must explain the skipped version: %s", status.String())
	}
}

func TestHistoryImportFailedExtractionCanRetry(t *testing.T) {
	f := newSetupTestFixture(t, "before")
	if _, _, err := freezeHistory(t.Context(), f.storage, nil); err != nil {
		t.Fatal(err)
	}
	calls := 0
	extract := func(string) (string, error) { calls++; return "", errors.New("agent unavailable") }
	_ = historyWorker(t, f, distillCommandOptions{}, extract)
	if calls == 0 || len(importState(t, f).Pending) != 1 {
		t.Fatal("failure counted as completion")
	}
	if err := historyWorker(t, f, distillCommandOptions{}, func(string) (string, error) { return "", nil }); err != nil || len(importState(t, f).Pending) != 0 {
		t.Fatalf("retry: %v", err)
	}
}

func TestHistoryImportEmptyIsFinal(t *testing.T) {
	f := newSetupTestFixture(t)
	f.writeSessions(t)
	if h, fresh, err := freezeHistory(t.Context(), f.storage, nil); err != nil || !fresh || h.Total != 0 {
		t.Fatalf("empty: %+v %v", h, err)
	}
	f.writeSessions(t, "live")
	if h, fresh, err := freezeHistory(t.Context(), f.storage, nil); err != nil || fresh || h.Total != 0 {
		t.Fatalf("reopened: %+v %v", h, err)
	}
}

func TestHistoryImportUpgradeNeedsExplicitConsent(t *testing.T) {
	f := newSetupTestFixture(t, "existing")
	if err := writeSetupRecord(filepath.Dir(f.storage.HeadPath), setupRecord{Workspace: "default"}); err != nil {
		t.Fatal(err)
	}
	opts := defaultSetupOptions()
	opts.noDaemon, opts.yes = true, true
	rec := &recordedSetup{agent: "codex"}
	runSetupForTest(t, f, opts, rec)
	if rec.spawnCalls != 0 {
		t.Fatal("upgrade launched an import")
	}
	f.writeSessions(t, "existing", "live")
	opts.backfill = true
	runSetupForTest(t, f, opts, rec)
	if rec.spawnCalls != 1 || len(importState(t, f).Pending) != 1 {
		t.Fatal("explicit resume must use the selection from upgrade")
	}
}

func TestHistoryImportConcurrentSelection(t *testing.T) {
	f := newSetupTestFixture(t, "original")
	type outcome struct {
		fresh bool
		err   error
	}
	outcomes := make(chan outcome, 2)
	for range 2 {
		go func() {
			_, fresh, err := freezeHistory(t.Context(), f.storage, nil)
			outcomes <- outcome{fresh, err}
		}()
	}
	a, b := <-outcomes, <-outcomes
	if a.err != nil || b.err != nil || a.fresh == b.fresh {
		t.Fatalf("expected one initial offer: %+v %+v", a, b)
	}
}

func TestHistoryImportPartialInventory(t *testing.T) {
	f := newSetupTestFixture(t, "healthy")
	m, err := bmanifest.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Sources.Sessions.UnavailableSessions = []bmanifest.UnavailableSession{
		{SessionID: "missing", Branch: "main"}, {SessionID: "missing", Branch: "other"},
		{SessionID: "healthy", Branch: "other"},
	}
	if err := writeBrainManifestAndReadme(f.storage.BrainDir, *m); err != nil {
		t.Fatal(err)
	}
	opts := defaultSetupOptions()
	opts.yes, opts.noDaemon = true, true
	rec := &recordedSetup{agent: "codex"}
	out := runSetupTerseForTest(t, f, opts, rec)
	if rec.spawnCalls != 1 || !strings.Contains(out, "1 skipped") {
		t.Fatalf("expected one import and one visible skip, launches=%d: %s", rec.spawnCalls, out)
	}
	h := importState(t, f)
	if h.Total != 2 || h.Skipped != 1 || len(h.Pending) != 1 || h.Pending["healthy"] == "" {
		t.Fatalf("partial selection: %+v", h)
	}
	f.writeSessions(t, "healthy", "missing", "live")
	calls := 0
	if err := historyWorker(t, f, distillCommandOptions{}, func(prompt string) (string, error) {
		calls++
		if !strings.Contains(prompt, "marker healthy") {
			t.Errorf("unexpected import: %s", prompt)
		}
		return "", nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := importState(t, f).status(); calls != 1 || got.Skipped != 1 || got.Distilled != 1 || got.Pending() != 0 {
		t.Fatalf("unexpected resumed import: calls=%d %+v", calls, got)
	}
}

func TestHistoryImportIncompleteAndDamagedState(t *testing.T) {
	f := newSetupTestFixture(t, "one")
	m, err := bmanifest.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	m.Sources.Sessions.Sessions = nil
	m.Sources.Sessions.UnavailableSessions = []bmanifest.UnavailableSession{{SessionID: "missing"}}
	if err := writeBrainManifestAndReadme(f.storage.BrainDir, *m); err != nil {
		t.Fatal(err)
	}
	if _, _, err := freezeHistory(t.Context(), f.storage, nil); err == nil {
		t.Fatal("incomplete selection")
	}
	path := historyImportPath(f.storage)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete selection was saved: %v", err)
	}
	f.writeSessions(t, "one", "two")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := freezeHistory(t.Context(), f.storage, nil); err == nil {
		t.Fatal("replaced unreadable selection")
	}
}

func TestHistoryImportKeepsSelectedVersionAndChecksNewCoverage(t *testing.T) {
	f := newSetupTestFixture(t)
	dir := f.storage.BrainDir
	branchless := singleImportRow(t, dir, "zz", "", "branchless\n", setupTestNow)
	named := singleImportRow(t, dir, "aa", "main", "selected\n", setupTestNow)
	for _, rows := range [][]exportSession{{branchless, named}, {named, branchless}} {
		if got := latestHistoryRows(rows)["s1"]; got.LatestCheckpoint != "aa" {
			t.Fatalf("wrong tie break: %+v", got)
		}
	}
	publishSingleImportRows(t, dir, "compact", branchless, named)
	if _, _, err := freezeHistory(t.Context(), f.storage, nil); err != nil {
		t.Fatal(err)
	}
	live := singleImportRow(t, dir, "bb", "main", "new work\n", setupTestNow.Add(time.Hour))
	publishSingleImportRows(t, dir, "compact", named, live)
	h := importState(t, f)
	rows, err := h.selectRows(t.Context(), dir, []exportSession{live, named}, nil)
	if err != nil || len(rows) != 1 || rows[0].LatestCheckpoint != "aa" {
		t.Fatalf("replaced selected version: %+v %v", rows, err)
	}
	if err := historyWorker(t, f, distillCommandOptions{covered: map[string]bool{coveredSessionKey("s1", "aa"): true}}, func(string) (string, error) { t.Error("processed covered session"); return "", nil }); err != nil {
		t.Fatal(err)
	}
	if h := importState(t, f); h.Covered != 1 || len(h.Pending) != 0 {
		t.Fatalf("state=%+v", h)
	}
}

func TestHistoryImportInterruptedAfterCacheWrite(t *testing.T) {
	f := newSetupTestFixture(t, "one", "two")
	h, _, err := freezeHistory(t.Context(), f.storage, nil)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	extract := func(input string) (string, error) {
		calls++
		return "project.testing.rules\tKeep completed extraction results.\n", nil
	}
	if err := historyWorker(t, f, distillCommandOptions{maxSessions: 1}, extract); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the cache write but before the selection write.
	if err := writeJSONFile(historyImportPath(f.storage), h); err != nil {
		t.Fatal(err)
	}
	if err := historyWorker(t, f, distillCommandOptions{maxSessions: 1}, extract); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(importState(t, f).Pending) != 0 {
		t.Fatalf("calls=%d state=%+v", calls, importState(t, f))
	}
}

func TestSetupResumeNeverSuggestsUnrestrictedDistillation(t *testing.T) {
	f := newSetupTestFixture(t, "original")
	opts := defaultSetupOptions()
	opts.noBackfill, opts.noDaemon = true, true
	out := runSetupForTest(t, f, opts, &recordedSetup{agent: "codex"})
	if !strings.Contains(out, "setup --backfill") || strings.Contains(out, "entire-brain distill") || strings.Contains(out, "entire brain distill") {
		t.Fatalf("resume must stay within the historical selection:\n%s", out)
	}
}
