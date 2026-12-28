package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestMemorySettlesLaterExternalProofAfterCancellation(t *testing.T) {
	for _, history := range []string{"settled cancellation", "repeat cancel after fresh proof"} {
		for _, entry := range []string{"reconcile", "worker"} {
			t.Run(history+"/"+entry, func(t *testing.T) {
				opts, dir := memoryAdminCommandFixture(t)
				now := opts.Now().UTC()
				opts.Now = func() time.Time { return now }
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				const rel = "sessions/alpha.jsonl"
				writeEpisodeFixtureManifest(t, dir, now, m.RepoKey, []sessionFixture{{id: "alpha", branch: "main", relPath: rel}})
				if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeInput := func(text string) string {
					t.Helper()
					data := fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", text)
					if err := os.WriteFile(filepath.Join(dir, rel), []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
					digest, err := sessionTranscriptDigest(dir, rel)
					if err != nil {
						t.Fatal(err)
					}
					return digest
				}
				a := writeInput("A")
				ref, _ := conversationSessionRef(m.RepoKey, "main", "alpha", a)
				id := memoryJobID(m.RepoKey, ref, a, memoryJobKindProjection)
				readJob := func() memoryJob {
					t.Helper()
					j, err := memoryJobByID(dir, id)
					if err != nil {
						t.Fatal(err)
					}
					return j
				}
				run := func(args ...string) {
					t.Helper()
					out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
					if err != nil {
						t.Fatalf("%v: %s %s %v", args, out, stderr, err)
					}
					if args[1] == "worker" {
						var s memoryWorkerStats
						if err := json.Unmarshal([]byte(out), &s); err != nil || s.Paused || s.AlreadyActive || s.PrepassFailed {
							t.Fatalf("inactive worker: %s %v", out, err)
						}
					}
				}
				prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
				t.Cleanup(func() {
					memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
				})
				memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
				memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
				writes := 0
				countWrite := func(d, path string, data []byte, mode os.FileMode) error {
					err := write(d, path, data, mode)
					if err == nil && d == dir && path == bmanifest.FileName {
						writes++
					}
					return err
				}
				legacy := history == "repeat cancel after fresh proof"
				var accepted *memoryCancellationRequest
				func() {
					stop := new(int)
					defer func() {
						historyProjectionWriteFile = countWrite
						if p := recover(); p != nil && p != stop {
							panic(p)
						}
					}()
					historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
						if accepted == nil {
							if j := readJob(); j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != 1 {
								t.Fatalf("expected A's real first claim: %+v", j)
							}
							run("memory", "cancel", id, "--json")
							accepted, err = loadMemoryCancellationRequest(dir, id)
							if err != nil || accepted == nil {
								t.Fatalf("first cancellation was not acknowledged: %+v %v", accepted, err)
							}
							if legacy {
								panic(stop)
							}
						}
						return countWrite(d, path, data, mode)
					}
					runMemoryProjectionLaneTest(t, dir, now)
				}()
				j := readJob()
				if accepted == nil || writes != 0 {
					t.Fatalf("cancelled claim created proof: accepted=%+v writes=%d", accepted, writes)
				}
				if legacy {
					if j.State != memoryJobStateRunning {
						t.Fatalf("A was not abandoned: %+v", j)
					}
					now = now.Add(time.Minute)
					writeInput("B")
					run("memory", "reconcile")
					// Pinned upstream retired the running A when B first appeared,
					// with its original start time and still-acknowledged marker.
					old := memoryJob{JobID: j.JobID, Kind: j.Kind, RepoKey: j.RepoKey, SessionID: j.SessionID, SessionRef: j.SessionRef, Branch: j.Branch,
						InputDigest: j.InputDigest, Trigger: j.Trigger, State: memoryJobStateSuperseded, Attempt: j.Attempt, CreatedAt: j.CreatedAt, AvailableAt: j.AvailableAt, StartedAt: j.StartedAt, FinishedAt: &now}
					if err := saveMemoryJob(dir, old); err != nil {
						t.Fatal(err)
					}
					run("memory", "worker", "--once")
					r, err := loadMemoryCancellationRequest(dir, id)
					if readJob().State != memoryJobStateSuperseded || r == nil || err != nil || !r.RequestedAt.Equal(accepted.RequestedAt) || writes != 1 {
						t.Fatalf("pinned supersession did not preserve A's request: %+v %v writes=%d", r, err, writes)
					}
					writeInput("A")
				} else if j.State != memoryJobStateCancelled || j.Attempt != 1 || j.CancelRequestedAt == nil || !j.CancelRequestedAt.Equal(accepted.RequestedAt) {
					t.Fatalf("regular cancellation failed to settle: %+v", j)
				}

				before := writes
				settled := readJob().FinishedAt
				now = now.Add(time.Minute)
				run("refresh", "history")
				m, err = bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				proofs, current := loadProjectionState(dir, m.Sources.History)
				proof, ok := proofs.receiptFor(ref)
				if writes != before+1 || !current || !ok || proof.InputDigest != a || !proof.CompletedAt.After(accepted.RequestedAt) || settled == nil || !proof.CompletedAt.After(*settled) {
					t.Fatalf("missing strictly later A publication: %+v settled=%v writes=%d", proof, settled, writes)
				}
				if legacy {
					now = now.Add(time.Minute)
					run("memory", "cancel", id, "--json")
				}
				if entry == "worker" {
					run("memory", "worker", "--once")
				} else {
					run("memory", "reconcile", "--json")
				}
				j = readJob()
				r, err := loadMemoryCancellationRequest(dir, id)
				if j.State != memoryJobStateComplete || j.Attempt != 1 || j.OwnerToken != "" || r != nil || err != nil || writes != before+1 {
					t.Fatalf("later proof did not settle A at its original attempt without publishing: row=%+v marker=%+v err=%v writes=%d", j, r, err, writes)
				}
			})
		}
	}
}
