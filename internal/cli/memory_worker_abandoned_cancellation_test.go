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

func TestWorkerRecoversAbandonedProjectionCancellation(t *testing.T) {
	for _, scenario := range []string{"restore A and repeat cancel", "B independently published"} {
		t.Run(scenario, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			now := opts.Now()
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
			input := func(text string) string {
				t.Helper()
				body := []byte(fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", text))
				if err := os.WriteFile(filepath.Join(dir, rel), body, 0o600); err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("sha256:%x", sha256.Sum256(body))
			}
			command := func(args ...string) {
				t.Helper()
				if out, err := execute(t, NewRootCommand(opts), args...); err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
			}
			a := input("original A")
			ref, _ := conversationSessionRef(m.RepoKey, "main", "alpha", a)
			proven := func(want string) {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil || m == nil || m.Sources == nil || m.Sources.History == nil {
					t.Fatalf("no active history: %v", err)
				}
				state, current := loadProjectionState(dir, m.Sources.History)
				receipt, ok := state.receiptFor(ref)
				if !current || !ok || receipt.InputDigest != want {
					t.Fatalf("active proof for alpha = %q, current=%t; want %q", receipt.InputDigest, current, want)
				}
			}
			runMemoryProjectionLaneTest(t, dir, now)
			proven(a)
			b := input("replacement B")
			id := memoryJobID(m.RepoKey, ref, b, memoryJobKindProjection)
			job := func() memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			request := func() *memoryCancellationRequest {
				t.Helper()
				r, err := loadMemoryCancellationRequest(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			// Interrupt the real worker at its first staging write. The coordinator
			// lock is released by unwinding, leaving its claimed job unsettled.
			func() {
				original := historyProjectionWriteFile
				exit := new(int)
				defer func() {
					historyProjectionWriteFile = original
					if got := recover(); got != exit {
						t.Fatalf("B's worker did not stop at staging: %v", got)
					}
				}()
				historyProjectionWriteFile = func(string, string, []byte, os.FileMode) error {
					if j := job(); j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != 1 {
						t.Fatalf("B was not claimed: %+v", j)
					}
					command("memory", "cancel", id, "--json")
					panic(exit)
				}
				runMemoryProjectionLaneTest(t, dir, now)
			}()
			if j := job(); j.State != memoryJobStateRunning || request() == nil {
				t.Fatalf("abandoned B lacks an acknowledged cancellation: %+v", j)
			}
			proven(a)
			if scenario == "B independently published" {
				// A direct history refresh can publish proof without claiming B.
				if _, err := writeBrainHistoryIndexAndSourceContext(context.Background(), dir, now, nil); err != nil {
					t.Fatal(err)
				}
				proven(b)
				restart := runMemoryProjectionLaneTest(t, dir, now)
				if restart.JobsRecovered != 1 {
					t.Fatalf("worker failed to recover B's claim: %+v", restart)
				}
				if j := job(); j.State != memoryJobStateComplete || j.Attempt != 1 || request() != nil {
					t.Fatalf("already published B should settle from proof: %+v", j)
				}
				proven(b)
				return
			}
			input("original A")
			restart := runMemoryProjectionLaneTest(t, dir, now)
			if restart.JobsRecovered != 1 {
				t.Fatalf("worker failed to recover B's claim: %+v", restart)
			}
			command("memory", "reconcile")
			proven(a)
			if j := job(); j.State != memoryJobStateCancelled && request() == nil {
				t.Errorf("reconciliation lost B's outstanding cancellation: %+v", j)
			}
			command("memory", "cancel", id, "--json")
			if j := job(); j.State != memoryJobStateCancelled && request() == nil {
				t.Errorf("repeating cancel discarded B's acknowledged request: %+v", j)
			}
			input("replacement B")
			now = now.Add(24 * time.Hour)
			runMemoryProjectionLaneTest(t, dir, now)
			if j := job(); j.State != memoryJobStateCancelled || j.Attempt != 1 {
				t.Errorf("B ran again or lost its cancellation after a repeat cancel: %+v", j)
			}
			proven(a)
		})
	}
}
