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
		{"successful last attempt displaced before reclaim", memoryJobMaxAttempts, memoryJobStateComplete},
		{"explicit retry displaced before reclaim", memoryJobMaxAttempts, memoryJobStateRetryable},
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
			manual := tc.name == "explicit retry displaced before reclaim"
			repeated := tc.name == "successful last attempt displaced before reclaim" || manual
			writes := 0
			if repeated {
				run("memory", "reconcile")
				if manual {
					run("memory", "retry", f.a.JobID)
				}
				if j, err := memoryJobByID(f.dir, f.a.JobID); err != nil || j.State != memoryJobStatePending || j.Attempt != memoryJobMaxAttempts {
					t.Fatalf("restored A was not authorized: %+v %v", j, err)
				}
				path := filepath.Join(f.dir, "sessions", "alpha.jsonl")
				if err := os.WriteFile(path, input("replacement input"), 0o600); err != nil {
					t.Fatal(err)
				}
				run("memory", "reconcile")
				if j, err := memoryJobByID(f.dir, f.a.JobID); err != nil || j.State != memoryJobStateSuperseded || j.Attempt != memoryJobMaxAttempts {
					t.Fatalf("A was not displaced before its claim: %+v %v", j, err)
				}
				if err := os.WriteFile(path, input("alpha"), 0o600); err != nil {
					t.Fatal(err)
				}
				writer := historyProjectionWriteFile
				historyProjectionWriteFile = func(dir, rel string, data []byte, mode os.FileMode) error {
					err := writer(dir, rel, data, mode)
					if err == nil && rel == bmanifest.FileName {
						writes++
					}
					return err
				}
				t.Cleanup(func() { historyProjectionWriteFile = writer })
				if manual {
					// A clock correction can put the saved authorization in the future.
					// It must stay pending until the original instant, even at attempt five.
					authorized, err := memoryJobByID(f.dir, f.a.JobID)
					if err != nil {
						t.Fatal(err)
					}
					clock := authorized.AvailableAt.Add(-time.Minute)
					f.opts.Now = func() time.Time { return clock }
					run("memory", "worker", "--once")
					waiting, err := memoryJobByID(f.dir, f.a.JobID)
					if err != nil || waiting.State != memoryJobStatePending || waiting.Attempt != authorized.Attempt || !waiting.AvailableAt.Equal(authorized.AvailableAt) || writes != 0 {
						t.Fatalf("displaced authorization before due: %+v writes=%d err=%v", waiting, writes, err)
					}
					clock = authorized.AvailableAt
				}
			}

			run("memory", "worker", "--once")
			got, err := memoryJobByID(f.dir, f.a.JobID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.settled == memoryJobStateComplete || tc.settled == "proof" || repeated {
				if got.State != memoryJobStateComplete || got.Attempt != settled.Attempt+1 {
					t.Fatalf("previous success was treated as exhausted: %+v", got)
				}
				if repeated {
					m, err := bmanifest.Load(f.dir)
					if err != nil {
						t.Fatal(err)
					}
					proof, current := loadProjectionState(f.dir, m.Sources.History)
					receipt, ok := proof.receiptFor(f.a.SessionRef)
					if !current || !ok || receipt.InputDigest != f.a.InputDigest || writes != 1 {
						t.Fatalf("second restoration: proof=%+v writes=%d", receipt, writes)
					}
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

	type heldCase struct {
		state                             string
		publishedB, dropProof, foreground bool
	}
	var cases []heldCase
	for _, state := range []string{memoryJobStateCancelled, memoryJobStateExcluded} {
		cases = append(cases, heldCase{state: state, publishedB: true})
		for _, dropProof := range []bool{false, true} {
			for _, foreground := range []bool{false, true} {
				cases = append(cases, heldCase{state: state, dropProof: dropProof, foreground: foreground})
			}
		}
	}
	for _, hold := range cases {
		name := hold.state + " with current A receipt"
		if hold.publishedB {
			name = hold.state + " with current B receipt"
		}
		if hold.dropProof {
			name = hold.state + " without a current receipt"
		}
		if hold.foreground {
			name += " foreground"
		}

		t.Run(name, func(t *testing.T) {
			state := hold.state
			f := setup(t, hold.publishedB, nil)
			if hold.dropProof {
				m, err := bmanifest.Load(f.dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(f.dir, filepath.FromSlash(m.Sources.History.ProjectionStatePath))); err != nil {
					t.Fatal(err)
				}
			}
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
			runJSON := func(result any, args ...string) {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(f.opts), args...)
				if err != nil || json.Unmarshal([]byte(out), result) != nil {
					t.Fatalf("%v: %v, stdout=%s stderr=%s", args, err, out, stderr)
				}
			}
			before := snapshot(t, f.dir)
			type reconcileResult struct {
				Created     int                    `json:"jobs_created"`
				WouldCreate int                    `json:"jobs_would_create"`
				Changed     int                    `json:"jobs_changed"`
				Receipt     memoryOperationReceipt `json:"receipt"`
			}
			var plan reconcileResult
			runJSON(&plan, "memory", "reconcile", "--dry-run", "--json")
			wantChanges := 1
			if hold.publishedB {
				wantChanges = 0
			}
			if !plan.Receipt.DryRun || plan.Created != 0 || plan.WouldCreate != 0 || plan.Changed != wantChanges || len(plan.Receipt.Artifacts) != wantChanges || snapshot(t, f.dir) != before {
				t.Fatalf("held A dry run: %+v", plan)
			}
			if hold.publishedB {
				reconcile(t, f)
				if snapshot(t, f.dir) != before {
					t.Fatal("reconcile changed held A or completed B")
				}
				return
			}
			change := plan.Receipt.Artifacts[0]
			if change.Path != memoryJobRel(f.b.JobID) || change.PriorState != memoryJobStatePending || change.NewState != memoryJobStateSuperseded {
				t.Fatalf("dry run did not identify the obsolete queued job: %+v", change)
			}

			write := historyProjectionWriteFile
			t.Cleanup(func() { historyProjectionWriteFile = write })
			publications := 0
			historyProjectionWriteFile = func(dir, rel string, data []byte, mode os.FileMode) error {
				err := write(dir, rel, data, mode)
				if err == nil && rel == bmanifest.FileName {
					publications++
				}
				return err
			}
			runWorker := func() memoryWorkerStats {
				t.Helper()
				var stats memoryWorkerStats
				runJSON(&stats, "memory", "worker", "--once")
				if stats.Paused || stats.AlreadyActive || stats.PrepassFailed || stats.HealthDegraded {
					t.Fatalf("worker did not run: %+v", stats)
				}
				return stats
			}
			job := func(id string) memoryJob {
				t.Helper()
				j, err := memoryJobByID(f.dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			if hold.foreground {
				var applied reconcileResult
				runJSON(&applied, "memory", "reconcile", "--json")
				if applied.Receipt.DryRun || applied.Changed != 1 || len(applied.Receipt.Artifacts) != 1 || !reflect.DeepEqual(applied.Receipt.Artifacts[0], change) ||
					!reflect.DeepEqual(job(a.JobID), a) || job(f.b.JobID).State != memoryJobStateSuperseded || job(f.b.JobID).Attempt != 0 || publications != 0 {
					t.Fatalf("foreground retirement of queued B: %+v", applied)
				}
			}
			stats := runWorker()
			obsolete := job(f.b.JobID)
			if stats.JobsCreated != 0 || stats.JobsCompleted != 0 || stats.JobsRetried != 0 || publications != 0 ||
				!reflect.DeepEqual(job(a.JobID), a) || obsolete.State != memoryJobStateSuperseded || obsolete.Attempt != 0 {
				t.Fatalf("obsolete B drove work for held A: A=%+v B=%+v worker=%+v publications=%d", job(a.JobID), obsolete, stats, publications)
			}

			// A genuine independent claim can subsequently publish shared
			// proof. Cancellation may settle from that proof; exclusion persists.
			m, err := bmanifest.Load(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			const peerPath = "sessions/peer.jsonl"
			if err := os.WriteFile(filepath.Join(f.dir, peerPath), input("peer"), 0o600); err != nil {
				t.Fatal(err)
			}
			m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, exportSession{SessionID: "peer", Branch: "main", TranscriptPath: peerPath, CreatedAt: m.GeneratedAt})
			if err := writeBrainManifestAndReadme(f.dir, *m); err != nil {
				t.Fatal(err)
			}
			stats = runWorker()
			m, err = bmanifest.Load(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			proof, current := loadProjectionState(f.dir, m.Sources.History)
			peerDigest, err := sessionTranscriptDigest(f.dir, peerPath)
			if err != nil {
				t.Fatal(err)
			}
			peerRef, _ := conversationSessionRef(m.RepoKey, "main", "peer", peerDigest)
			peer := job(memoryJobID(m.RepoKey, peerRef, peerDigest, memoryJobKindProjection))
			peerProof, hasPeer := proof.receiptFor(peerRef)
			aProof, hasA := proof.receiptFor(a.SessionRef)
			wantA, wantCompleted := state, 1
			if state == memoryJobStateCancelled {
				wantA, wantCompleted = memoryJobStateComplete, 2
			}
			gotA := job(a.JobID)
			if publications != 1 || stats.JobsCreated != 1 || stats.JobsCompleted != wantCompleted || stats.JobsRetried != 0 ||
				!current || !hasPeer || peerProof.InputDigest != peerDigest || peer.State != memoryJobStateComplete || peer.Attempt != 1 ||
				!hasA || aProof.InputDigest != a.InputDigest || gotA.State != wantA || gotA.Attempt != a.Attempt || !reflect.DeepEqual(job(f.b.JobID), obsolete) {
				t.Fatalf("independent worker/proof settlement: A=%+v peer=%+v worker=%+v publications=%d proof=%+v", gotA, peer, stats, publications, proof)
			}
		})
	}
}
