package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestMemoryReconcileRecurringUnreadableTranscript(t *testing.T) {
	opts, dir := memoryAdminCommandFixture(t)
	ref := addMemoryAdminConversationFixture(t, dir, opts.Now())
	m, err := bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	readable := m.Sources.Sessions.Sessions[0].TranscriptPath
	state, current := loadProjectionState(dir, m.Sources.History)
	if receipt, ok := state.receiptFor(ref); !current || !ok || receipt.InputDigest == "" {
		t.Fatalf("missing initial published proof: %+v", state)
	}
	const missing = "sessions/main/missing-transcript.jsonl"
	reconcilePath := func(path string) {
		t.Helper()
		m.Sources.Sessions.Sessions[0].TranscriptPath = path
		if err := writeBrainManifestAndReadme(dir, *m); err != nil {
			t.Fatal(err)
		}
		runMissingTranscriptCommand(t, opts, "memory", "reconcile")
	}

	reconcilePath(missing)
	first := visibleMissingTranscriptJob(t, opts, ref)
	reconcilePath(readable)
	reconcilePath(missing)
	again := visibleMissingTranscriptJob(t, opts, ref)
	if again.JobID != first.JobID || again.InputDigest != first.InputDigest || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("recurring missing path replaced its original job: %+v -> %+v", first, again)
	}
	before := loadMemoryJobs(dir)
	out := runMissingTranscriptCommand(t, opts, "memory", "retry", first.JobID, "--dry-run", "--json")
	var plan struct {
		Matched  int                    `json:"jobs_matched"`
		Eligible int                    `json:"jobs_eligible"`
		Receipt  memoryOperationReceipt `json:"receipt"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil || plan.Matched != 1 || plan.Eligible != 1 || !plan.Receipt.DryRun || len(plan.Receipt.Artifacts) != 1 {
		t.Fatalf("expected a manual retry dry run for one invalid job: %s (%v)", out, err)
	}
	artifact := plan.Receipt.Artifacts[0]
	if artifact.Path != memoryJobRel(first.JobID) || artifact.PriorState != memoryJobStateInvalid || artifact.NewState != memoryJobStatePending || !reflect.DeepEqual(loadMemoryJobs(dir), before) {
		t.Fatalf("unexpected retry plan or durable mutation: %+v", plan)
	}

	for _, order := range []string{"readable first", "missing first"} {
		t.Run("manual retry before readable input/"+order, func(t *testing.T) {
			testRetriedFallbackWithReadableInput(t, order == "missing first")
		})
		t.Run(order, func(t *testing.T) {
			testMixedTranscriptPaths(t, order == "missing first")
		})
	}
}

func runMissingTranscriptCommand(t *testing.T, opts Options, args ...string) string {
	t.Helper()
	out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
	if err != nil {
		t.Fatalf("%v: %v\n%s\n%s", args, err, out, stderr)
	}
	return out
}

func visibleMissingTranscriptJob(t *testing.T, opts Options, ref string) memoryJob {
	t.Helper()
	var list struct {
		Jobs []memoryJob `json:"jobs"`
	}
	out := runMissingTranscriptCommand(t, opts, "memory", "jobs", "--session-ref", ref, "--state", "invalid", "--json")
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Jobs) != 1 {
		t.Fatalf("expected one visible invalid job: %s (%v)", out, err)
	}
	j := list.Jobs[0]
	if j.JobID == "" || j.InputDigest == "" || j.State != memoryJobStateInvalid || j.Attempt != 0 || j.Error == nil || j.Error.Code != "memory_source_unreadable" {
		t.Fatalf("unreadable transcript diagnostic: %+v", j)
	}
	return j
}

func testMixedTranscriptPaths(t *testing.T, missingFirst bool) {
	t.Helper()
	opts, dir := memoryAdminCommandFixture(t)
	ref := addMemoryAdminConversationFixture(t, dir, opts.Now())
	m, err := bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	readable := m.Sources.Sessions.Sessions[0]
	duplicate := readable
	duplicate.TranscriptPath = "sessions/main/duplicate.jsonl"
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(readable.TranscriptPath)))
	if err != nil {
		t.Fatal(err)
	}
	duplicateFile := filepath.Join(dir, filepath.FromSlash(duplicate.TranscriptPath))
	// Identical bytes make the surviving transcript's receipt current in
	// either manifest order, including when the first entry disappears.
	if err := os.WriteFile(duplicateFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m.Sources.Sessions.Sessions = []exportSession{readable, duplicate}
	if missingFirst {
		m.Sources.Sessions.Sessions = []exportSession{duplicate, readable}
	}
	if err := writeBrainManifestAndReadme(dir, *m); err != nil {
		t.Fatal(err)
	}
	if _, err := writeBrainHistoryIndexAndSource(dir, opts.Now(), nil); err != nil {
		t.Fatal(err)
	}
	m, err = bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	proof, current := loadProjectionState(dir, m.Sources.History)
	receipt, ok := proof.receiptFor(ref)
	digest, err := sessionTranscriptDigest(dir, readable.TranscriptPath)
	if err != nil || !current || !ok || receipt.InputDigest != digest {
		t.Fatalf("shared receipt before file removal: %+v %v", receipt, err)
	}
	if err := os.Remove(duplicateFile); err != nil {
		t.Fatal(err)
	}

	runMissingTranscriptCommand(t, opts, "memory", "reconcile")
	first := visibleMissingTranscriptJob(t, opts, ref)
	for pass := 0; pass < 2; pass++ {
		for _, dry := range []bool{true, false} {
			args := []string{"memory", "reconcile", "--json"}
			if dry {
				args = append(args, "--dry-run")
			}
			out := runMissingTranscriptCommand(t, opts, args...)
			var result struct {
				Changed     int                    `json:"jobs_changed"`
				Created     int                    `json:"jobs_created"`
				WouldCreate int                    `json:"jobs_would_create"`
				Receipt     memoryOperationReceipt `json:"receipt"`
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil || result.Receipt.DryRun != dry || result.Changed != 0 || result.Created != 0 || result.WouldCreate != 0 || len(result.Receipt.Artifacts) != 0 {
				t.Fatalf("unchanged mixed catalog on pass %d dry-run=%t: %s (%v)", pass, dry, out, err)
			}
			if got := visibleMissingTranscriptJob(t, opts, ref); !reflect.DeepEqual(got, first) {
				t.Fatalf("fallback job changed: %+v -> %+v", first, got)
			}
		}
	}
}

func testRetriedFallbackWithReadableInput(t *testing.T, missingFirst bool) {
	opts, dir := memoryAdminCommandFixture(t)
	now := opts.Now().UTC()
	opts.Now = func() time.Time { return now }
	m, err := bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	missing := exportSession{SessionID: "alpha", Branch: "main", TranscriptPath: "sessions/missing.jsonl", CreatedAt: now}
	m.Sources.Sessions.Sessions = []exportSession{missing}
	if err := writeBrainManifestAndReadme(dir, *m); err != nil {
		t.Fatal(err)
	}
	runMissingTranscriptCommand(t, opts, "memory", "reconcile")
	ref, _ := conversationSessionRef(m.RepoKey, "main", "alpha", "")
	f := visibleMissingTranscriptJob(t, opts, ref)
	runMissingTranscriptCommand(t, opts, "memory", "retry", f.JobID)
	job := func(id string) memoryJob {
		t.Helper()
		j, err := memoryJobByID(dir, id)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	if j := job(f.JobID); j.State != memoryJobStatePending || j.Attempt != 0 {
		t.Fatalf("explicit retry did not queue F: %+v", j)
	}

	a := missing
	a.TranscriptPath = "sessions/readable.jsonl"
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, a.TranscriptPath), []byte(`{"type":"user","message":{"role":"user","content":"alpha"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.Sources.Sessions.Sessions = []exportSession{a, missing}
	if missingFirst {
		m.Sources.Sessions.Sessions = []exportSession{missing, a}
	}
	if err := writeBrainManifestAndReadme(dir, *m); err != nil {
		t.Fatal(err)
	}
	digest, err := sessionTranscriptDigest(dir, a.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	aID := memoryJobID(m.RepoKey, ref, digest, memoryJobKindProjection)

	prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
	t.Cleanup(func() {
		memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
	})
	memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	publications := 0
	historyProjectionWriteFile = func(d, rel string, data []byte, mode os.FileMode) error {
		err := write(d, rel, data, mode)
		if err == nil && rel == bmanifest.FileName {
			publications++
		}
		return err
	}
	worker := func() memoryWorkerStats {
		t.Helper()
		var stats memoryWorkerStats
		out := runMissingTranscriptCommand(t, opts, "memory", "worker", "--once")
		if err := json.Unmarshal([]byte(out), &stats); err != nil || stats.Paused || stats.AlreadyActive || stats.PrepassFailed || stats.HealthDegraded {
			t.Fatalf("expected an active worker pass: %s (%v)", out, err)
		}
		return stats
	}
	stats := worker()
	diagnostic := visibleMissingTranscriptJob(t, opts, ref)
	if diagnostic.JobID != f.JobID || diagnostic.InputDigest != f.InputDigest {
		t.Fatalf("retry lost original fallback identity: %+v -> %+v", f, diagnostic)
	}
	healthy := job(aID)
	if publications != 1 || stats.JobsCompleted != 1 || stats.JobsRetried != 0 || healthy.State != memoryJobStateComplete || healthy.Attempt != 1 || job(f.JobID).Attempt != 0 {
		t.Fatalf("expected only readable A to be claimed and published: A=%+v F=%+v stats=%+v publications=%d", healthy, job(f.JobID), stats, publications)
	}
	m, err = bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	proof, current := loadProjectionState(dir, m.Sources.History)
	r, found := proof.receiptFor(ref)
	if !current || !found || r.InputDigest != digest {
		t.Fatalf("missing readable A receipt: %+v", proof)
	}

	now = now.Add(memoryJobRetryDelays[0] + time.Second)
	stats = worker()
	if publications != 1 || stats.JobsCompleted != 0 || stats.JobsRetried != 0 || !reflect.DeepEqual(job(aID), healthy) || !reflect.DeepEqual(visibleMissingTranscriptJob(t, opts, ref), diagnostic) {
		t.Fatalf("later due pass repeated healthy work: A=%+v F=%+v stats=%+v publications=%d", job(aID), job(f.JobID), stats, publications)
	}
}
