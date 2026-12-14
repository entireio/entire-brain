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
	for _, tc := range []struct {
		name, entry string
		failures    int
		legacy      bool
	}{
		{"reconcile", "reconcile", memoryJobMaxAttempts, false},
		{"worker", "worker", memoryJobMaxAttempts, false},
		{"pinned complete row", "reconcile", memoryJobMaxAttempts, true},
		{"below cap", "worker", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			for i := 1; i <= tc.failures; i++ {
				s := run("memory", "worker", "--once")
				j := job()
				if s.JobsRetried != 1 || j.State != memoryJobStateRetryable || j.Attempt != i || j.Error == nil ||
					len(claims) != i || claims[i-1] != (claim{id, i}) || writes != 1 {
					t.Fatalf("failed A attempt %d: job=%+v claims=%v writes=%d", i, j, claims, writes)
				}
				if i < tc.failures {
					now = j.AvailableAt
				}
			}
			deadline := job().AvailableAt
			capped := tc.failures == memoryJobMaxAttempts
			if (capped && !deadline.Equal(now.Add(100*365*24*time.Hour))) || (!capped && !deadline.Equal(now.Add(5*time.Minute))) {
				t.Fatalf("initial retry deadline after %d claims is %v, now %v", tc.failures, deadline, now)
			}
			fail = false
			checkpoint(x)
			if proof(a) != original {
				t.Fatal("reactivation did not select the project's original receipt")
			}
			if tc.entry == "reconcile" {
				run("memory", "reconcile", "--json")
			} else {
				run("memory", "worker", "--once")
			}
			reactivated := job()
			if reactivated.JobID != id || reactivated.State != memoryJobStateComplete || reactivated.Attempt != tc.failures ||
				!reactivated.AvailableAt.Equal(deadline) || writes != 1 || len(claims) != tc.failures || proof(a) != original {
				t.Fatalf("reactivating A performed new work: %+v, %v, %d writes", reactivated, claims, writes)
			}
			if tc.legacy {
				// Install the exact serialized completion from 14ac3a9 without
				// passing it through the current writer before reconciliation.
				var fields map[string]json.RawMessage
				if err := json.Unmarshal([]byte(pinnedExhaustedCompletion), &fields); err != nil || fields["retry_deferred"] != nil || fields["retry_exhausted"] != nil {
					t.Fatalf("invalid pinned completion: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, memoryJobRel(id)), []byte(pinnedExhaustedCompletion), 0o600); err != nil {
					t.Fatal(err)
				}
				old := job()
				if old.JobID != id || old.State != memoryJobStateComplete || old.Attempt != tc.failures || !old.AvailableAt.Equal(deadline) {
					t.Fatalf("pinned writer did not leave the expected manual-only park: %+v", old)
				}
			}
			now = now.Add(time.Minute)
			b := input("B")
			bID := memoryJobID(key, ref, b, memoryJobKindProjection)
			s := run("memory", "worker", "--once")
			if s.JobsCompleted != 1 || len(claims) != tc.failures+1 || claims[len(claims)-1] != (claim{bID, 1}) || writes != 2 {
				t.Fatalf("B did not publish once: %+v claims=%v writes=%d", s, claims, writes)
			}
			bProof := proof(b)
			input("A")
			if capped {
				now = now.Add(24 * time.Hour)
			} else {
				now = deadline.Add(-time.Second)
			}
			for _, stage := range []string{"restored", "idle"} {
				stats := run("memory", "worker", "--once")
				current := job()
				h := manifest().Sources.History
				receipts, valid := loadProjectionState(dir, h)
				r, found := receipts.receiptFor(ref)
				t.Logf("%s: id=%s state=%s attempt=%d due=%v completed=%d owned claims=%v publications=%d",
					stage, current.JobID, current.State, current.Attempt, current.AvailableAt, stats.JobsCompleted, claims, writes)
				if current.JobID != id || current.State != memoryJobStateRetryable || current.Attempt != tc.failures || !current.AvailableAt.Equal(deadline) ||
					stats.JobsCompleted != 0 || len(claims) != tc.failures+1 || writes != 2 || !valid || !found || r.InputDigest != b || h.ProjectionStateDigest != bProof {
					t.Errorf("%s failed to preserve A's retry deadline and B's active proof: %+v, writes=%d", stage, current, writes)
				}
				if stage == "restored" {
					now = now.Add(time.Second - time.Nanosecond)
				}
			}
			if capped {
				run("memory", "retry", id, "--json")
				if released := job(); released.State != memoryJobStatePending || released.Attempt != tc.failures || writes != 2 {
					t.Fatalf("explicit retry did not release the original job without a claim: %+v, writes=%d", released, writes)
				}
			} else {
				now = deadline
			}
			retried := run("memory", "worker", "--once")
			completed := job()
			if completed.JobID != id || completed.State != memoryJobStateComplete || completed.Attempt != tc.failures+1 ||
				retried.JobsCompleted != 1 || len(claims) != tc.failures+2 || claims[len(claims)-1] != (claim{id, tc.failures + 1}) || writes != 3 {
				t.Fatalf("authorized retry: %+v, claims=%v, writes=%d", completed, claims, writes)
			}
			proof(a)
		})
	}
}

// Exact job file written by 14ac3a985d25 after five failures and reactivation
// of the original receipt. Its manual-only deadline is the legacy evidence.
const pinnedExhaustedCompletion = `{
  "schema_version": 2,
  "job_id": "job:04298e1abd7ec8544682ea3e8905bd52",
  "kind": "deterministic_projection",
  "repo_key": "gh/example/repo",
  "session_id": "alpha",
  "session_ref": "conversation-session:72d62a95bb223de67f4b7e920ec8ff445ae44447b09ac38d7109ecf0e7f572b5",
  "branch": "main",
  "input_digest": "sha256:f52d91450692026ffc65dc7688f1aa8bc2893b389d29471662d62a085339c478",
  "trigger": "worker",
  "state": "complete",
  "attempt": 5,
  "created_at": "2026-08-09T20:00:01Z",
  "available_at": "2126-07-16T22:36:01Z",
  "started_at": "2026-08-09T22:36:01Z",
  "finished_at": "2026-08-09T22:36:01Z"
}
`
