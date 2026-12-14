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

func TestWorkerTakeoverOrdersExternalRefreshAgainstCancellation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		attempt     int
		late, stale bool
	}{
		{"refresh before cancel", 1, false, false},
		{"refresh before cancel on fifth attempt then checkpoint advances", memoryJobMaxAttempts, false, true},
		{"refresh after cancel", 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			var clock atomic.Int64
			clock.Store(opts.Now().UnixNano())
			opts.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
			m, err := bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			const rel = "sessions/alpha.jsonl"
			writeEpisodeFixtureManifest(t, dir, opts.Now(), m.RepoKey, []sessionFixture{{id: "alpha", branch: "main", checkpoint: "aaa111aaa111", relPath: rel}})
			writeBundleTestFile(t, filepath.Join(dir, rel), `{"type":"user","message":{"role":"user","content":"alpha"}}`+"\n")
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
				var s memoryWorkerStats
				if args[1] == "worker" && (json.Unmarshal([]byte(out), &s) != nil || s.AlreadyActive || s.Paused || s.PrepassFailed) {
					t.Fatalf("worker did not run: %s", out)
				}
				return s
			}
			prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
			t.Cleanup(func() {
				memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
			})
			memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
			memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
			var claims []int
			writes, external := 0, false
			var claimed memoryJob
			var accepted *memoryCancellationRequest
			var commitTime time.Time
			var receiptDigest string
			exit := new(int)
			historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
				if d == dir && !external && strings.HasPrefix(path, historystore.StagingDir+"/") && filepath.Base(path) == historystore.IndexFileName {
					j := job()
					if j.State != memoryJobStateRunning || j.OwnerToken == "" {
						t.Fatalf("worker staged without original owner: %+v", j)
					}
					claims = append(claims, j.Attempt)
					if j.Attempt < tc.attempt {
						return os.ErrPermission
					}
					if claimed.JobID == "" {
						claimed = j
						cancel := func() {
							clock.Add(int64(time.Minute))
							run("memory", "cancel", id, "--json")
							var err error
							accepted, err = loadMemoryCancellationRequest(dir, id)
							if err != nil || accepted == nil || !accepted.RequestedAt.Equal(opts.Now()) {
								t.Fatalf("no original acknowledgement: %+v %v", accepted, err)
							}
						}
						if tc.late {
							cancel()
						}
						// Staging runs outside the Brain lock. Let the foreground command
						// commit normally while this original owner still holds the job.
						clock.Add(int64(time.Minute))
						commitTime = opts.Now()
						external = true
						run("refresh", "history")
						external = false
						m, err := bmanifest.Load(dir)
						if err != nil {
							t.Fatal(err)
						}
						source := m.Sources.History
						proofs, current := loadProjectionState(dir, source)
						r, ok := proofs.receiptFor(ref)
						if !current || !ok || r.InputDigest != digest || !r.CompletedAt.Equal(commitTime) || writes != 1 {
							t.Fatalf("external publication missing: %+v writes=%d", r, writes)
						}
						receiptDigest = source.ProjectionStateDigest
						if !tc.late {
							cancel()
						}
						if j := job(); j.OwnerToken != claimed.OwnerToken || j.State != memoryJobStateRunning || j.Attempt != tc.attempt || (accepted.RequestedAt.Before(commitTime) != tc.late) {
							t.Fatalf("incorrect ownership or ordering: %+v request=%+v proof=%s", j, accepted, commitTime)
						}
						panic(exit)
					}
				}
				err := write(d, path, data, mode)
				if err == nil && d == dir && path == bmanifest.FileName {
					writes++
				}
				return err
			}
			for i := 1; i < tc.attempt; i++ {
				stats := run("memory", "worker", "--once")
				j := job()
				if j.State != memoryJobStateRetryable || j.Attempt != i || stats.JobsRetried != 1 || writes != 0 {
					t.Fatalf("setup attempt %d: %+v stats=%+v writes=%d", i, j, stats, writes)
				}
				clock.Store(j.AvailableAt.UnixNano())
			}
			func() {
				defer func() {
					if got := recover(); got != exit {
						t.Fatalf("owner did not exit while staging: %v", got)
					}
				}()
				run("memory", "worker", "--once")
			}()
			if j := job(); j.OwnerToken != claimed.OwnerToken || j.State != memoryJobStateRunning || j.Attempt != tc.attempt || len(claims) != tc.attempt || writes != 1 {
				t.Fatalf("lost original owner: %+v claims=%v writes=%d", j, claims, writes)
			}
			if tc.stale {
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				m.Sources.Sessions.Sessions[0].LatestCheckpoint = "bbb222bbb222"
				if err := writeBrainManifestAndReadme(dir, *m); err != nil {
					t.Fatal(err)
				}
				input, err := sessionTranscriptDigest(dir, rel)
				if _, state, _ := loadProjectionStateChecked(dir, m.Sources.History); state != projectionStateStale || err != nil || input != digest || m.Sources.History.ProjectionStateDigest != receiptDigest {
					t.Fatalf("checkpoint failed to stale same-input receipt: %s, %s, %v", state, input, err)
				}
			}
			want := memoryJobStateCancelled
			if tc.late {
				want = memoryJobStateComplete
			}
			for pass := 0; pass < 2; pass++ {
				clock.Add(int64(time.Minute))
				stats := run("memory", "worker", "--once")
				j := job()
				marker, err := loadMemoryCancellationRequest(dir, id)
				t.Logf("takeover pass=%d state=%s attempt=%d claims=%v total_publications=%d stats=%+v marker=%+v", pass+1, j.State, j.Attempt, claims, writes, stats, marker)
				if j.State != want || j.JobID != id || j.OwnerToken != "" || j.Attempt != tc.attempt || marker != nil || err != nil || writes != 1 || len(claims) != tc.attempt {
					t.Fatalf("incorrect takeover: %+v claims=%v writes=%d marker=%+v err=%v", j, claims, writes, marker, err)
				}
				if !tc.late && (j.CancelRequestedAt == nil || !j.CancelRequestedAt.Equal(accepted.RequestedAt)) {
					t.Fatalf("original cancellation time missing: %+v", j)
				}
				if (pass == 0 && stats.JobsRecovered != 1) || (pass == 1 && stats.JobsCreated+stats.JobsRecovered+stats.JobsRetried+stats.JobsCompleted+stats.JobsCancelled != 0) {
					t.Fatalf("unexpected takeover or idle replay: %+v", stats)
				}
			}
		})
	}
}
