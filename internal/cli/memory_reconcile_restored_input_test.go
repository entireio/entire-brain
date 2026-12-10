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

// TestMemoryReconcilePreservesRestoredInputGuards drives the real
// `memory reconcile` command after A -> B -> A and proves that restoring A
// never disturbs a live claim or an operator-set exclusion/cancellation.
func TestMemoryReconcilePreservesRestoredInputGuards(t *testing.T) {
	prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
	memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })

	type fixture struct {
		opts Options
		dir  string
		a, b memoryJob
	}
	input := func(text string) []byte {
		return []byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + text + `"}]}}` + "\n")
	}
	// setup leaves A superseded by B, and the canonical input restored to A.
	setup := func(t *testing.T, publishB bool) fixture {
		t.Helper()
		opts, dir := memoryAdminCommandFixture(t)
		write := func(data []byte) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, "sessions", "alpha.jsonl"), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		m, err := bmanifest.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
			t.Fatal(err)
		}
		write(input("alpha"))
		m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, exportSession{SessionID: "alpha", Branch: "main", TranscriptPath: "sessions/alpha.jsonl", CreatedAt: m.GeneratedAt})
		if err := writeBrainManifestAndReadme(dir, *m); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) {
			t.Helper()
			if out, stderr, err := executeSplit(t, NewRootCommand(opts), args...); err != nil {
				t.Fatalf("%v: %v %s %s", args, err, out, stderr)
			}
		}
		run("memory", "worker", "--once")
		var f fixture
		f.opts, f.dir = opts, dir
		for _, j := range loadMemoryJobs(dir) {
			f.a = j
		}
		write(input("replacement input"))
		if publishB {
			run("memory", "worker", "--once")
		} else {
			run("memory", "reconcile")
		}
		for _, j := range loadMemoryJobs(dir) {
			if j.InputDigest != f.a.InputDigest {
				f.b = j
			}
		}
		if a, _ := memoryJobByID(dir, f.a.JobID); f.b.JobID == "" || a.State != memoryJobStateSuperseded {
			t.Fatalf("A->B history not established: a=%+v b=%+v", a, f.b)
		}
		write(input("alpha"))
		return f
	}
	reconcile := func(t *testing.T, f fixture, args ...string) {
		t.Helper()
		if out, err := execute(t, NewRootCommand(f.opts), append([]string{"memory", "reconcile"}, args...)...); err != nil {
			t.Fatalf("reconcile %v: %v %s", args, err, out)
		}
	}
	snapshot := func(t *testing.T, dir string) string {
		t.Helper()
		data, err := json.Marshal(loadMemoryJobs(dir))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	t.Run("live claim", func(t *testing.T) {
		f := setup(t, false)
		now := time.Now().UTC()
		claimed, err := transitionMemoryJob(f.dir, f.b, memoryJobStateRunning, now, "")
		if err != nil {
			t.Fatal(err)
		}
		claimed.OwnerToken = "other-worker"
		beat := now
		claimed.HeartbeatAt = &beat
		if err := saveMemoryJob(f.dir, claimed); err != nil {
			t.Fatal(err)
		}
		if err := writeMemoryCancellationRequest(f.dir, claimed, now); err != nil {
			t.Fatal(err)
		}
		persisted, err := memoryJobByID(f.dir, claimed.JobID)
		if err != nil || persisted.State != memoryJobStateRunning || persisted.OwnerToken != "other-worker" || persisted.HeartbeatAt == nil || persisted.Attempt != 1 {
			t.Fatalf("claim not persisted: %+v, %v", persisted, err)
		}
		if req, err := loadMemoryCancellationRequest(f.dir, claimed.JobID); err != nil || req == nil {
			t.Fatalf("cancellation request not persisted: %v %v", req, err)
		}

		before := snapshot(t, f.dir)
		reconcile(t, f, "--dry-run")
		if after := snapshot(t, f.dir); after != before {
			t.Fatalf("dry-run changed durable jobs:\n%s\n%s", before, after)
		}

		reconcile(t, f)
		got, err := memoryJobByID(f.dir, claimed.JobID)
		if err != nil || !reflect.DeepEqual(got, persisted) {
			t.Fatalf("live claim disturbed: %+v -> %+v, %v", persisted, got, err)
		}
		if req, err := loadMemoryCancellationRequest(f.dir, claimed.JobID); err != nil || req == nil {
			t.Fatalf("cancellation request lost: %v %v", req, err)
		}
		// A's receipt never left the projection, so A settles from that proof.
		if a, err := memoryJobByID(f.dir, f.a.JobID); err != nil || a.State != memoryJobStateComplete || a.Attempt != f.a.Attempt {
			t.Fatalf("A not settled from its current receipt: %+v, %v", a, err)
		}
	})

	for _, state := range []string{memoryJobStateExcluded, memoryJobStateCancelled} {
		t.Run(state, func(t *testing.T) {
			f := setup(t, true)
			a, err := memoryJobByID(f.dir, f.a.JobID)
			if err != nil {
				t.Fatal(err)
			}
			a.State = state
			finished := time.Now().UTC()
			a.FinishedAt = &finished
			if err := saveMemoryJob(f.dir, a); err != nil {
				t.Fatal(err)
			}
			before := snapshot(t, f.dir)
			reconcile(t, f)
			if after := snapshot(t, f.dir); after != before {
				t.Fatalf("%s job was reopened or its neighbours changed:\n%s\n%s", state, before, after)
			}
		})
	}
}
