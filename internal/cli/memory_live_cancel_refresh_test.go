package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/historystore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestLiveOwnerSettlesRefreshCommittedAfterCancel(t *testing.T) {
	for _, entry := range []string{"reconcile", "worker"} {
		t.Run(entry, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			start := opts.Now().UTC()
			var minute atomic.Int64
			opts.Now = func() time.Time { return start.Add(time.Duration(minute.Load()) * time.Minute) }
			m, err := bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			const rel = "sessions/alpha.jsonl"
			writeEpisodeFixtureManifest(t, dir, start, m.RepoKey, []sessionFixture{{id: "alpha", branch: "main", relPath: rel}})
			writeBundleTestFile(t, filepath.Join(dir, rel), `{"type":"user","message":{"role":"user","content":"alpha"}}`+"\n")
			digest, err := sessionTranscriptDigest(dir, rel)
			if err != nil {
				t.Fatal(err)
			}
			ref, _ := conversationSessionRef(m.RepoKey, "main", "alpha", digest)
			id := memoryJobID(m.RepoKey, ref, digest, memoryJobKindProjection)
			job := func() memoryJob {
				t.Helper()
				got, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			run := func(args ...string) memoryWorkerStats {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
				if err != nil {
					t.Fatalf("%v: %v\n%s\n%s", args, err, out, stderr)
				}
				var stats memoryWorkerStats
				if args[1] == "worker" && (json.Unmarshal([]byte(out), &stats) != nil || stats.Paused || stats.AlreadyActive || stats.PrepassFailed) {
					t.Fatalf("inactive worker: %s", out)
				}
				return stats
			}
			prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
			t.Cleanup(func() {
				memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
			})
			memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
			memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }

			var claimed memoryJob
			external := false
			writes := 0
			checkReceipt := func() {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				proofs, current := loadProjectionState(dir, m.Sources.History)
				r, ok := proofs.receiptFor(ref)
				if !current || !ok || r.InputDigest != digest || !r.CompletedAt.Equal(start.Add(2*time.Minute)) {
					t.Fatalf("lost external refresh proof: current=%v receipt=%+v", current, r)
				}
			}
			historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
				if err := write(d, path, data, mode); err != nil {
					return err
				}
				if d != dir {
					return nil
				}
				if path == bmanifest.FileName {
					writes++
					if !external {
						t.Fatal("worker published a replacement")
					}
				}
				if claimed.JobID != "" || !strings.HasPrefix(path, historystore.StagingDir+"/") || filepath.Base(path) != projectionStateFileName {
					return nil
				}
				// The worker has written its staging receipt and has released the Brain
				// lock. Both foreground commands take their ordinary production locks.
				claimed = job()
				if claimed.State != memoryJobStateRunning || claimed.OwnerToken == "" || claimed.Attempt != 1 || writes != 0 {
					t.Fatalf("no original live claim: %+v writes=%d", claimed, writes)
				}
				minute.Store(1)
				run("memory", "cancel", id, "--json")
				request, err := loadMemoryCancellationRequest(dir, id)
				if err != nil || request == nil || !request.RequestedAt.Equal(start.Add(time.Minute)) {
					t.Fatalf("missing acknowledgement: %+v, %v", request, err)
				}
				minute.Store(2)
				external = true
				run("refresh", "history")
				external = false
				checkReceipt()
				current := job()
				marker, err := loadMemoryCancellationRequest(dir, id)
				if writes != 1 || current.State != memoryJobStateRunning || current.OwnerToken != claimed.OwnerToken || current.Attempt != claimed.Attempt || err != nil || !reflect.DeepEqual(request, marker) {
					t.Fatalf("refresh changed live ownership or acknowledgement: job=%+v request=%+v marker=%+v writes=%d err=%v", current, request, marker, writes, err)
				}
				minute.Store(3)
				return nil
			}
			run("memory", "worker", "--once")
			settled := job()
			marker, err := loadMemoryCancellationRequest(dir, id)
			if writes != 1 || settled.JobID != claimed.JobID || settled.OwnerToken != "" || settled.Attempt != claimed.Attempt ||
				(settled.State != memoryJobStateCancelled && settled.State != memoryJobStateComplete) || marker != nil || err != nil {
				t.Fatalf("owner did not settle: %+v marker=%+v writes=%d err=%v", settled, marker, writes, err)
			}
			args := []string{"memory", "reconcile", "--json"}
			if entry == "worker" {
				args = []string{"memory", "worker", "--once"}
			}
			var completed memoryJob
			for pass := 0; pass < 2; pass++ {
				minute.Store(int64(4 + pass))
				stats := run(args...)
				got := job()
				checkReceipt()
				t.Logf("entry=%s pass=%d after_owner=%s after_entry=%s attempt=%d external_writes=%d", entry, pass+1, settled.State, got.State, got.Attempt, writes)
				if got.State != memoryJobStateComplete || got.JobID != claimed.JobID || got.OwnerToken != "" || got.Attempt != claimed.Attempt || writes != 1 {
					t.Fatalf("fresh proof failed to settle original claim: %+v writes=%d", got, writes)
				}
				if pass == 1 && (!reflect.DeepEqual(completed, got) || stats.JobsCreated+stats.JobsCompleted+stats.JobsRetried+stats.JobsRecovered+stats.JobsCancelled != 0) {
					t.Fatalf("replay changed settled job: %+v stats=%+v", got, stats)
				}
				completed = got
			}
		})
	}
}
