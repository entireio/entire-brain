package cli

import (
	"encoding/json"
	"reflect"
	"testing"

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
	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s\n%s", args, err, out, stderr)
		}
		return out
	}
	reconcilePath := func(path string) {
		t.Helper()
		m.Sources.Sessions.Sessions[0].TranscriptPath = path
		if err := writeBrainManifestAndReadme(dir, *m); err != nil {
			t.Fatal(err)
		}
		run("memory", "reconcile")
	}
	invalid := func() memoryJob {
		t.Helper()
		var list struct {
			Jobs []memoryJob `json:"jobs"`
		}
		out := run("memory", "jobs", "--session-ref", ref, "--state", "invalid", "--json")
		if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Jobs) != 1 {
			t.Fatalf("expected one visible invalid job: %s (%v)", out, err)
		}
		j := list.Jobs[0]
		if j.JobID == "" || j.InputDigest == "" || j.State != memoryJobStateInvalid || j.Attempt != 0 || j.Error == nil || j.Error.Code != "memory_source_unreadable" {
			t.Fatalf("unreadable transcript diagnostic: %+v", j)
		}
		return j
	}

	reconcilePath(missing)
	first := invalid()
	reconcilePath(readable)
	reconcilePath(missing)
	again := invalid()
	if again.JobID != first.JobID || again.InputDigest != first.InputDigest || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("recurring missing path replaced its original job: %+v -> %+v", first, again)
	}
	before := loadMemoryJobs(dir)
	out := run("memory", "retry", first.JobID, "--dry-run", "--json")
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
}
