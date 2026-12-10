package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestWorkerDistinguishesOldReceiptFromCommitDuringFinalClaim(t *testing.T) {
	for _, scenario := range []string{"interrupted before commit", "acknowledged cancel before commit", "interrupted after commit"} {
		t.Run(scenario, func(t *testing.T) {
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
			writeEpisodeFixtureManifest(t, dir, now, key, []sessionFixture{{id: "alpha", branch: "main", relPath: rel}})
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
			b := input("B")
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
			for attempt := 1; attempt < memoryJobMaxAttempts; attempt++ {
				stats := runMemoryProjectionLaneTest(t, dir, now)
				j := job()
				if stats.JobsRetried != 1 || j.State != memoryJobStateRetryable || j.Attempt != attempt || !j.AvailableAt.After(now) {
					t.Fatalf("B attempt %d: %+v, %+v", attempt, j, stats)
				}
				now = j.AvailableAt
			}
			commits := scenario == "interrupted after commit"
			cancel := scenario == "acknowledged cancel before commit"
			func() {
				exit := new(int)
				defer func() {
					historyProjectionWriteFile = original
					if got := recover(); got != exit {
						t.Fatalf("fifth claim did not reach the interruption: %v", got)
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
			if j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != memoryJobMaxAttempts || j.StartedAt == nil || !j.StartedAt.After(old.GeneratedAt) {
				t.Fatalf("older proof must precede the unsettled fifth claim: %+v", j)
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
