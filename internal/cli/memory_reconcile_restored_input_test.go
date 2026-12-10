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
	setup := func(t *testing.T, publishB bool, beforeReplacement func(Options, string, memoryJob)) fixture {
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
		if beforeReplacement != nil {
			beforeReplacement(opts, dir, f.a)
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
		a, err := memoryJobByID(dir, f.a.JobID)
		parked := a.State == memoryJobStateRetryable && a.Attempt >= memoryJobMaxAttempts
		if err != nil || f.b.JobID == "" || (a.State != memoryJobStateSuperseded && !parked) {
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

	for _, tc := range []struct {
		name    string
		attempt int
		settled string
	}{
		{"parked at retry limit", memoryJobMaxAttempts, memoryJobStateRetryable},
		{"waiting for retry", 2, memoryJobStateRetryable},
		{"legacy backoff released by manual retry", 2, memoryJobStateRetryable},
		{"succeeded at last attempt", memoryJobMaxAttempts, memoryJobStateComplete},
		{"satisfied by published receipt while parked", memoryJobMaxAttempts, "proof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var settled memoryJob
			f := setup(t, true, func(opts Options, dir string, a memoryJob) {
				// Restore an existing worker's persisted claim and drive its real
				// settlement, including the deadline on a failed attempt.
				a.State, a.Attempt = memoryJobStateRunning, tc.attempt
				var err error
				next, reason := tc.settled, ""
				if tc.settled == memoryJobStateRetryable || tc.settled == "proof" {
					next, reason = memoryJobStateRetryable, "memory_source_stale"
				}
				settled, err = transitionMemoryJob(dir, a, next, opts.Now(), reason)
				if err != nil {
					t.Fatal(err)
				}
				if tc.settled == "proof" {
					// A's receipt was already published. Reconcile must actually use
					// it to settle the parked job before B supersedes that success.
					if out, err := execute(t, NewRootCommand(opts), "memory", "reconcile"); err != nil {
						t.Fatalf("shared proof: %s %v", out, err)
					}
					settled, err = memoryJobByID(dir, a.JobID)
					if err != nil || settled.State != memoryJobStateComplete || settled.Attempt != tc.attempt {
						t.Fatalf("shared proof did not settle A: %+v %v", settled, err)
					}
				}
			})
			legacy := tc.name == "legacy backoff released by manual retry"
			if legacy {
				// A job superseded by the pinned predecessor kept its retry
				// deadline and count, but the writer cleared the prior error.
				old, err := memoryJobByID(f.dir, f.a.JobID)
				if err != nil || old.State != memoryJobStateSuperseded || old.Attempt != 2 || !old.AvailableAt.After(f.opts.Now()) {
					t.Fatalf("invalid legacy seed: %+v %v", old, err)
				}
				legacyRow := memoryJob{
					JobID: old.JobID, Kind: old.Kind, RepoKey: old.RepoKey, SessionID: old.SessionID,
					SessionRef: old.SessionRef, Branch: old.Branch, InputDigest: old.InputDigest, Trigger: old.Trigger,
					State: old.State, Attempt: old.Attempt, CreatedAt: old.CreatedAt, AvailableAt: old.AvailableAt,
					StartedAt: old.StartedAt, FinishedAt: old.FinishedAt,
				}
				if err := saveMemoryJob(f.dir, legacyRow); err != nil {
					t.Fatal(err)
				}
			}

			run := func(args ...string) {
				t.Helper()
				if out, err := execute(t, NewRootCommand(f.opts), args...); err != nil {
					t.Fatalf("%v: %s %v", args, out, err)
				}
			}
			run("memory", "worker", "--once")
			got, err := memoryJobByID(f.dir, f.a.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.settled == memoryJobStateComplete || tc.settled == "proof" {
				if got.State != memoryJobStateComplete || got.Attempt != settled.Attempt+1 {
					t.Fatalf("previous success was treated as exhausted: %+v", got)
				}
				return
			}
			if got.Attempt != settled.Attempt || !got.AvailableAt.Equal(settled.AvailableAt) {
				t.Fatalf("restoration bypassed retry deadline or attempt cap: %+v -> %+v", settled, got)
			}
			if tc.attempt == memoryJobMaxAttempts || legacy {
				// A parked job must still be reachable through the public retry command.
				run("memory", "retry", got.JobID)
			} else {
				due := settled.AvailableAt.Add(time.Second)
				f.opts.Now = func() time.Time { return due }
			}
			run("memory", "worker", "--once")
			got, err = memoryJobByID(f.dir, f.a.JobID)
			if err != nil || got.State != memoryJobStateComplete || got.Attempt != settled.Attempt+1 {
				t.Fatalf("eligible retry did not settle: %+v, %v", got, err)
			}
		})
	}

	t.Run("live claim", func(t *testing.T) {
		f := setup(t, false, nil)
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

	for _, hold := range []struct {
		state      string
		publishedB bool
	}{
		{memoryJobStateCancelled, true}, {memoryJobStateCancelled, false},
		{memoryJobStateExcluded, true}, {memoryJobStateExcluded, false},
	} {
		name := hold.state + " with current A receipt"
		if hold.publishedB {
			name = hold.state + " with current B receipt"
		}
		t.Run(name, func(t *testing.T) {
			state := hold.state
			f := setup(t, hold.publishedB, nil)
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
