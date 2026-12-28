package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/historystore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestMemorySettlesRefreshStagedBeforeCancellation(t *testing.T) {
	for _, entry := range []string{"reconcile", "worker"} {
		t.Run(entry, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			start := opts.Now().UTC()
			var tick atomic.Int64
			opts.Now = func() time.Time { return start.Add(time.Duration(tick.Load()) * time.Minute) }

			m, err := bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			const rel = "sessions/alpha.jsonl"
			writeEpisodeFixtureManifest(t, dir, start, m.RepoKey, []sessionFixture{{id: "alpha", branch: "main", relPath: rel}})
			if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, rel), []byte(`{"type":"user","message":{"role":"user","content":"alpha"}}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			digest, err := sessionTranscriptDigest(dir, rel)
			if err != nil {
				t.Fatal(err)
			}
			ref, _ := conversationSessionRef(m.RepoKey, "main", "alpha", digest)
			id := memoryJobID(m.RepoKey, ref, digest, memoryJobKindProjection)
			job := func() memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			run := func(args ...string) memoryWorkerStats {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
				if err != nil {
					t.Fatalf("%v: %v %s %s", args, err, out, stderr)
				}
				var stats memoryWorkerStats
				if args[1] == "worker" && (json.Unmarshal([]byte(out), &stats) != nil || stats.Paused || stats.AlreadyActive || stats.PrepassFailed) {
					t.Fatalf("worker did not run: %s", out)
				}
				return stats
			}
			prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
			t.Cleanup(func() {
				memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
			})
			memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
			memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }

			publications := 0
			outerStage := ""
			var held memoryJob
			var accepted *memoryCancellationRequest
			// Staging files are written outside the publish lock. Run the
			// competing commands at that barrier, before the refresh can
			// promote its generation. Distinct preparation times give the
			// refresh and worker distinct staging directories.
			historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
				if err := write(d, path, data, mode); err != nil {
					return err
				}
				if d != dir {
					return nil
				}
				if path == bmanifest.FileName {
					publications++
					if held.State != memoryJobStateCancelled {
						t.Fatal("manifest published before cancellation settled")
					}
				}
				if !strings.HasPrefix(path, historystore.StagingDir+"/") || filepath.Base(path) != projectionStateFileName {
					return nil
				}
				if outerStage == "" {
					outerStage = path
					var staged projectionState
					if err := json.Unmarshal(data, &staged); err != nil {
						t.Fatal(err)
					}
					r, ok := staged.receiptFor(ref)
					if !ok || r.InputDigest != digest || !r.CompletedAt.Equal(start) {
						t.Fatalf("unexpected staged refresh receipt: %+v", r)
					}
					tick.Store(1)
					stats := run("memory", "worker", "--once")
					held = job()
					remaining, err := loadMemoryCancellationRequest(dir, id)
					if stats.JobsCancelled != 1 || stats.JobsCompleted != 0 || publications != 0 || held.State != memoryJobStateCancelled || held.Attempt != 1 ||
						accepted == nil || held.FinishedAt == nil || !held.FinishedAt.After(accepted.RequestedAt) || !accepted.RequestedAt.After(r.CompletedAt) || remaining != nil || err != nil {
						t.Fatalf("worker failed to settle cancellation before refresh publication: held=%+v request=%+v stats=%+v writes=%d err=%v", held, accepted, stats, publications, err)
					}
					tick.Store(4)
				} else if accepted == nil {
					if filepath.Dir(path) == filepath.Dir(outerStage) || job().State != memoryJobStateRunning || job().OwnerToken == "" {
						t.Fatal("competing worker did not own a distinct staged attempt")
					}
					tick.Store(2)
					run("memory", "cancel", id, "--json")
					var err error
					accepted, err = loadMemoryCancellationRequest(dir, id)
					if err != nil || accepted == nil {
						t.Fatalf("missing acknowledged request: %+v %v", accepted, err)
					}
					tick.Store(3)
				}
				return nil
			}

			run("refresh", "history")
			m, err = bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			proofs, current := loadProjectionState(dir, m.Sources.History)
			r, ok := proofs.receiptFor(ref)
			if publications != 1 || !current || !ok || r.InputDigest != digest || !r.CompletedAt.Equal(start) || job().State != memoryJobStateCancelled {
				t.Fatalf("staged refresh did not commit after the hold: receipt=%+v held=%+v writes=%d", r, job(), publications)
			}
			if entry == "worker" {
				run("memory", "worker", "--once")
			} else {
				run("memory", "reconcile", "--json")
			}
			got := job()
			if got.State != memoryJobStateComplete || got.Attempt != held.Attempt || got.JobID != held.JobID || got.OwnerToken != "" || publications != 1 {
				t.Fatalf("%s failed to settle from the later commit without new work: %+v, writes=%d", entry, got, publications)
			}
		})
	}
}
