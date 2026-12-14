package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestWorkerDistinguishesOldReceiptFromCommitDuringFinalClaim(t *testing.T) {
	type caseSpec struct {
		name, entry string
		attempt     int
	}
	cases := []caseSpec{
		{"interrupted before commit", "", memoryJobMaxAttempts},
		{"acknowledged cancel before commit", "", memoryJobMaxAttempts},
		{"interrupted after commit", "", memoryJobMaxAttempts},
		{"legacy later independent publication", "reconcile", memoryJobMaxAttempts},
	}
	for _, attempt := range []int{1, memoryJobMaxAttempts} {
		for _, entry := range []string{"reconcile", "worker"} {
			cases = append(cases, caseSpec{fmt.Sprintf("legacy cancel attempt %d %s", attempt, entry), entry, attempt})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			now := opts.Now()
			opts.Now = func() time.Time { return now }
			manifest := func() *exportManifest {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			const rel = "sessions/alpha.jsonl"
			key := manifest().RepoKey
			checkpoint, originalText := "", "B"
			if tc.entry != "" {
				checkpoint, originalText = "aaaaaaaaaaaa", "original A"
			}
			writeEpisodeFixtureManifest(t, dir, now, key, []sessionFixture{{id: "alpha", branch: "main", relPath: rel, checkpoint: checkpoint}})
			if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			input := func(text string) string {
				t.Helper()
				body := []byte(fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", text))
				if err := os.WriteFile(filepath.Join(dir, rel), body, 0o600); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("sha256:%x", sha256.Sum256(body))
			}
			b := input(originalText)
			ref, _ := conversationSessionRef(key, "main", "alpha", b)
			id := memoryJobID(key, ref, b, memoryJobKindProjection)
			job := func() memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			proof := func(want string) {
				t.Helper()
				state, current := loadProjectionState(dir, manifest().Sources.History)
				r, ok := state.receiptFor(ref)
				if !current || !ok || r.InputDigest != want {
					t.Fatalf("active proof = %+v, current=%t, want %s", r, current, want)
				}
			}
			old, err := writeBrainHistoryIndexAndSourceContext(context.Background(), dir, now, nil)
			if err != nil {
				t.Fatal(err)
			}
			proof(b)
			if tc.entry != "" {
				now = now.Add(time.Minute)
			}
			m := manifest()
			m.Sources.Sessions.Sessions[0].LatestCheckpoint = "bbbbbbbbbbbb"
			if err := writeBrainManifestAndReadme(dir, *m); err != nil {
				t.Fatal(err)
			}
			if _, current := loadProjectionState(dir, old); current {
				t.Fatal("advanced checkpoint did not make the old generation stale")
			}
			original := historyProjectionWriteFile
			t.Cleanup(func() { historyProjectionWriteFile = original })
			historyProjectionWriteFile = func(string, string, []byte, os.FileMode) error { return os.ErrPermission }
			for attempt := 1; attempt < tc.attempt; attempt++ {
				stats := runMemoryProjectionLaneTest(t, dir, now)
				j := job()
				if stats.JobsRetried != 1 || j.State != memoryJobStateRetryable || j.Attempt != attempt || !j.AvailableAt.After(now) {
					t.Fatalf("B attempt %d: %+v, %+v", attempt, j, stats)
				}
				now = j.AvailableAt
			}
			commits := tc.name == "interrupted after commit"
			cancel := tc.name == "acknowledged cancel before commit" || tc.entry != ""
			func() {
				exit := new(int)
				defer func() {
					historyProjectionWriteFile = original
					if got := recover(); got != exit {
						t.Fatalf("claim %d did not reach the interruption: %v", tc.attempt, got)
					}
				}()
				historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
					if commits && path != exportReadmeFileName {
						return original(d, path, data, mode)
					}
					if cancel {
						if out, err := execute(t, NewRootCommand(opts), "memory", "cancel", id, "--json"); err != nil {
							t.Fatalf("cancel: %v, %s", err, out)
						}
					}
					panic(exit)
				}
				runMemoryProjectionLaneTest(t, dir, now)
			}()
			j := job()
			if j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != tc.attempt || j.StartedAt == nil || !j.StartedAt.After(old.GeneratedAt) {
				t.Fatalf("older proof must precede the unsettled claim: %+v", j)
			}
			if request, err := loadMemoryCancellationRequest(dir, id); err != nil || (request != nil) != cancel {
				t.Fatalf("cancellation state before takeover: %+v, %v", request, err)
			}
			active := manifest().Sources.History
			if (active.ProjectionStatePath != old.ProjectionStatePath) != commits || (active.ProjectionStateDigest != old.ProjectionStateDigest) != commits {
				t.Fatalf("unexpected generation before takeover: old %+v, active %+v", old, active)
			}
			raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(active.ProjectionStatePath)))
			if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != active.ProjectionStateDigest {
				t.Fatalf("active receipt before takeover is not authentic: %v", err)
			}
			if commits {
				proof(b)
			}
			if tc.entry != "" {
				prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
				memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
				memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
				t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })
				publications := 0
				historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
					err := original(d, path, data, mode)
					if err == nil && d == dir && path == bmanifest.FileName {
						publications++
					}
					return err
				}
				run := func(args ...string) {
					t.Helper()
					out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
					if err != nil {
						t.Fatalf("%v: %s %s %v", args, out, stderr, err)
					}
					if args[1] == "worker" {
						var stats memoryWorkerStats
						if err := json.Unmarshal([]byte(out), &stats); err != nil || stats.Paused || stats.PrepassFailed || stats.AlreadyActive {
							t.Fatalf("worker did not execute: %s (%v)", out, err)
						}
					}
				}
				readJob := func(id string) memoryJob {
					t.Helper()
					got, err := memoryJobByID(dir, id)
					if err != nil {
						t.Fatal(err)
					}
					return got
				}

				// Pinned upstream superseded the active claim when the new
				// input arrived, leaving its acknowledged cancellation on disk.
				replacement := input("replacement B")
				run("memory", "reconcile", "--json")
				replacementID := memoryJobID(key, ref, replacement, memoryJobKindProjection)
				if other := readJob(replacementID); other.State != memoryJobStatePending || other.Attempt != 0 {
					t.Fatalf("replacement not queued: %+v", other)
				}
				legacy := memoryJob{JobID: j.JobID, Kind: j.Kind, RepoKey: j.RepoKey, SessionID: j.SessionID, SessionRef: j.SessionRef, Branch: j.Branch,
					InputDigest: j.InputDigest, Trigger: j.Trigger, State: memoryJobStateSuperseded, CreatedAt: j.CreatedAt, AvailableAt: j.AvailableAt,
					Attempt: j.Attempt, StartedAt: j.StartedAt, FinishedAt: &now}
				if err := saveMemoryJob(dir, legacy); err != nil {
					t.Fatal(err)
				}
				encoded, err := os.ReadFile(filepath.Join(dir, memoryJobRel(id)))
				var fields map[string]json.RawMessage
				if err != nil || json.Unmarshal(encoded, &fields) != nil || fields["claim_projection"] != nil || fields["superseded_from"] != nil {
					t.Fatalf("fixture is not the old job format: %s %v", encoded, err)
				}
				request, err := loadMemoryCancellationRequest(dir, id)
				if err != nil || request == nil {
					t.Fatalf("accepted marker missing: %+v %v", request, err)
				}

				// Restore the original bytes and checkpoint without running B
				// or refreshing history. This makes the old receipt current again.
				input(originalText)
				m = manifest()
				m.Sources.Sessions.Sessions[0].LatestCheckpoint = checkpoint
				if err := writeBrainManifestAndReadme(dir, *m); err != nil {
					t.Fatal(err)
				}
				proof(b)
				if source := manifest().Sources.History; source.ProjectionStateDigest != old.ProjectionStateDigest || source.ProjectionStatePath != old.ProjectionStatePath {
					t.Fatal("restoring metadata replaced the pre-claim proof")
				}
				wantState, setupWrites := memoryJobStateCancelled, 0
				if tc.name == "legacy later independent publication" {
					// This independent writer commits strictly after both the
					// accepted request and the durable supersession, unlike the
					// authenticated but pre-claim generation restored above.
					superseded := job()
					now = now.Add(time.Minute)
					source, err := writeBrainHistoryIndexAndSourceContext(context.Background(), dir, now, nil)
					if err != nil {
						t.Fatal(err)
					}
					state, current := loadProjectionState(dir, source)
					later, ok := state.receiptFor(ref)
					if !current || !ok || later.InputDigest != b || !later.CompletedAt.After(request.RequestedAt) || superseded.FinishedAt == nil ||
						!later.CompletedAt.After(*superseded.FinishedAt) || source.ProjectionStateDigest == old.ProjectionStateDigest || publications != 1 {
						t.Fatalf("later publication not established: %+v, %+v, writes=%d", later, superseded, publications)
					}
					wantState, setupWrites = memoryJobStateComplete, 1
				}
				if tc.entry == "worker" {
					run("memory", "worker", "--once")
				} else {
					run("memory", "reconcile", "--json")
				}
				got, other := job(), readJob(replacementID)
				remaining, err := loadMemoryCancellationRequest(dir, id)
				if err != nil || remaining != nil || got.State != wantState || got.Attempt != tc.attempt || got.OwnerToken != "" || got.HeartbeatAt != nil ||
					other.State != memoryJobStateSuperseded || other.Attempt != 0 || publications != setupWrites {
					t.Fatalf("%s settled against the wrong proof or ran B: original=%+v replacement=%+v marker=%+v writes=%d err=%v", tc.entry, got, other, remaining, publications, err)
				}
				if wantState == memoryJobStateCancelled && (got.CancelRequestedAt == nil || !got.CancelRequestedAt.Equal(request.RequestedAt)) {
					t.Fatalf("original cancellation timestamp lost: %+v", got)
				}
				run("memory", "worker", "--once")
				if got := job(); publications != setupWrites || got.State != wantState || got.Attempt != tc.attempt {
					t.Fatalf("idle worker changed A: %+v writes=%d", got, publications)
				}

				if tc.entry == "worker" && tc.attempt == memoryJobMaxAttempts {
					// A new independent peer now drives a real shared publication.
					// Its new receipt can settle A without another A claim.
					now = now.Add(time.Minute)
					const peerPath = "sessions/peer.jsonl"
					peerData := []byte(`{"type":"user","message":{"role":"user","content":"healthy peer"}}` + "\n")
					if err := os.WriteFile(filepath.Join(dir, peerPath), peerData, 0o600); err != nil {
						t.Fatal(err)
					}
					m = manifest()
					m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, exportSession{SessionID: "peer", Branch: "main", TranscriptPath: peerPath, CreatedAt: now})
					if err := writeBrainManifestAndReadme(dir, *m); err != nil {
						t.Fatal(err)
					}
					run("memory", "worker", "--once")
					proof(b)
					published := manifest().Sources.History
					state, current := loadProjectionState(dir, published)
					peerDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(peerData))
					peerRef, _ := conversationSessionRef(key, "main", "peer", peerDigest)
					peerReceipt, ok := state.receiptFor(peerRef)
					peer := readJob(memoryJobID(key, peerRef, peerDigest, memoryJobKindProjection))
					got = job()
					if !current || !ok || peerReceipt.InputDigest != peerDigest || peer.State != memoryJobStateComplete || peer.Attempt != 1 ||
						got.State != memoryJobStateComplete || got.Attempt != tc.attempt || publications != 1 || published.ProjectionStateDigest == old.ProjectionStateDigest {
						t.Fatalf("fresh shared publication failed to settle A and its peer: A=%+v peer=%+v writes=%d", got, peer, publications)
					}
				}
				return
			}
			a := input("A")
			restart := runMemoryProjectionLaneTest(t, dir, now.Add(time.Second))
			proof(a)
			if restart.JobsRecovered != 1 || (cancel && (restart.JobsCancelled != 1 || job().State != memoryJobStateCancelled)) {
				t.Errorf("abandoned B settlement: %+v, %+v", restart, job())
			}
			input("B")
			final := runMemoryProjectionLaneTest(t, dir, now.Add(24*time.Hour))
			got := job()
			if commits {
				if got.State != memoryJobStateComplete || got.Attempt != memoryJobMaxAttempts+1 {
					t.Fatalf("proved claim could not project again: %+v", got)
				}
				proof(b)
			} else {
				want := memoryJobStateRetryable
				if cancel {
					want = memoryJobStateCancelled
				}
				if got.State != want || got.Attempt != memoryJobMaxAttempts || final.JobsCompleted != 0 {
					t.Fatalf("pre-claim receipt revived an interrupted or cancelled fifth claim: %+v, %+v", got, final)
				}
				proof(a)
			}
		})
	}
}
