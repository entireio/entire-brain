package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/historystore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestMemoryWorkerOldReceiptCannotRefillAnExhaustedAttempt(t *testing.T) {
	for _, entry := range []string{"reconcile", "worker"} {
		t.Run(entry, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			now := opts.Now().UTC()
			opts.Now = func() time.Time { return now }
			manifest := func() *exportManifest {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			const rel, x, y = "sessions/alpha.jsonl", "aaa111aaa111", "bbb222bbb222"
			key := manifest().RepoKey
			writeEpisodeFixtureManifest(t, dir, now, key, []sessionFixture{{id: "alpha", branch: "main", relPath: rel, checkpoint: x}})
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
			checkpoint := func(cp string) {
				t.Helper()
				m := manifest()
				m.Sources.Sessions.Sessions[0].LatestCheckpoint = cp
				if err := writeBrainManifestAndReadme(dir, *m); err != nil {
					t.Fatal(err)
				}
			}
			a := input("A")
			ref, _ := conversationSessionRef(key, "main", "alpha", a)
			id := memoryJobID(key, ref, a, memoryJobKindProjection)
			job := func() memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			proof := func(want string) string {
				t.Helper()
				h := manifest().Sources.History
				state, current := loadProjectionState(dir, h)
				r, ok := state.receiptFor(ref)
				if !current || !ok || r.InputDigest != want {
					t.Fatalf("active proof: %+v, current=%t, want %s", r, current, want)
				}
				return h.ProjectionStateDigest
			}
			run := func(args ...string) memoryWorkerStats {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
				if err != nil {
					t.Fatalf("%v: %s %s %v", args, out, stderr, err)
				}
				var s memoryWorkerStats
				if args[1] == "worker" {
					if err := json.Unmarshal([]byte(out), &s); err != nil || s.AlreadyActive || s.Paused || s.PrepassFailed {
						t.Fatalf("inactive worker: %s %v", out, err)
					}
				}
				return s
			}
			prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
			t.Cleanup(func() {
				memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
			})
			memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
			memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
			type claim struct {
				id      string
				attempt int
			}
			var claims []claim
			writes, fail := 0, false
			historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
				if strings.HasPrefix(path, historystore.StagingDir+"/") && filepath.Base(path) == historystore.IndexFileName {
					for _, j := range loadMemoryJobs(dir) {
						if j.State == memoryJobStateRunning && j.OwnerToken != "" {
							claims = append(claims, claim{j.JobID, j.Attempt})
						}
					}
					if fail {
						return os.ErrPermission
					}
				}
				err := write(d, path, data, mode)
				if err == nil && path == bmanifest.FileName {
					writes++
				}
				return err
			}
			run("refresh", "history")
			original := proof(a)
			if writes != 1 || len(claims) != 0 {
				t.Fatal("the original receipt must precede all work claims")
			}
			checkpoint(y)
			if _, current := loadProjectionState(dir, manifest().Sources.History); current {
				t.Fatal("checkpoint Y did not invalidate the original receipt")
			}
			fail = true
			for i := 1; i <= memoryJobMaxAttempts; i++ {
				s := run("memory", "worker", "--once")
				j := job()
				if s.JobsRetried != 1 || j.State != memoryJobStateRetryable || j.Attempt != i || j.Error == nil ||
					len(claims) != i || claims[i-1] != (claim{id, i}) || writes != 1 {
					t.Fatalf("failed A attempt %d: job=%+v claims=%v writes=%d", i, j, claims, writes)
				}
				if i < memoryJobMaxAttempts {
					now = j.AvailableAt
				}
			}
			fail = false
			checkpoint(x)
			if proof(a) != original {
				t.Fatal("reactivation did not select the project's original receipt")
			}
			if entry == "reconcile" {
				run("memory", "reconcile", "--json")
			} else {
				run("memory", "worker", "--once")
			}
			reactivated := job()
			if reactivated.Attempt != memoryJobMaxAttempts || writes != 1 || len(claims) != memoryJobMaxAttempts || proof(a) != original {
				t.Fatalf("reactivating A performed new work: %+v, %v, %d writes", reactivated, claims, writes)
			}
			now = now.Add(time.Hour)
			b := input("B")
			bID := memoryJobID(key, ref, b, memoryJobKindProjection)
			s := run("memory", "worker", "--once")
			if s.JobsCompleted != 1 || len(claims) != memoryJobMaxAttempts+1 || claims[len(claims)-1] != (claim{bID, 1}) || writes != 2 {
				t.Fatalf("B did not publish once: %+v claims=%v writes=%d", s, claims, writes)
			}
			bProof := proof(b)
			input("A")
			now = now.Add(24 * time.Hour)
			last := run("memory", "worker", "--once")
			final := job()
			t.Logf("A job=%s reactivated=%s/%d return=%s/%d completed=%d owned staging claims=%v publications=%d",
				id, reactivated.State, reactivated.Attempt, final.State, final.Attempt, last.JobsCompleted, claims, writes)
			if final.JobID != id || final.Attempt != memoryJobMaxAttempts || len(claims) != memoryJobMaxAttempts+1 || last.JobsCompleted != 0 || writes != 2 {
				t.Fatalf("old receipt authorized another automatic A claim: claims=%v new publications=%d", claims, writes-2)
			}
			if proof(b) != bProof {
				t.Fatal("parked A replaced B's active generation")
			}
			run("memory", "retry", id, "--json")
			if released := job(); released.State != memoryJobStatePending || released.Attempt != memoryJobMaxAttempts || writes != 2 {
				t.Fatalf("explicit retry did not release the original job without a claim: %+v, writes=%d", released, writes)
			}
			retried := run("memory", "worker", "--once")
			completed := job()
			if completed.JobID != id || completed.State != memoryJobStateComplete || completed.Attempt != memoryJobMaxAttempts+1 ||
				retried.JobsCompleted != 1 || len(claims) != memoryJobMaxAttempts+2 || claims[len(claims)-1] != (claim{id, memoryJobMaxAttempts + 1}) || writes != 3 {
				t.Fatalf("worker after explicit retry: %+v, claims=%v, writes=%d", completed, claims, writes)
			}
			proof(a)
		})
	}
}
