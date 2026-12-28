package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

type cancellationAdmissionContext struct {
	context.Context
	check func()
}

func (c cancellationAdmissionContext) Err() error {
	c.check()
	return c.Context.Err()
}

func cancellationProbeStack(suffix string) bool {
	var pcs [48]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, suffix) {
			return true
		}
		if !more {
			return false
		}
	}
}

func TestMemoryWorkerCancellationWithClockCorrectionOrAdmissionDelay(t *testing.T) {
	for _, scenario := range []string{"old generation after clock correction", "cancel after clock sample before lock"} {
		t.Run(scenario, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			start := opts.Now().UTC()
			backwards := scenario == "old generation after clock correction"
			const rel = "sessions/alpha.jsonl"
			const original = "aaa111aaa111"
			m, err := bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			writeEpisodeFixtureManifest(t, dir, start, m.RepoKey, []sessionFixture{{id: "alpha", branch: "main", relPath: rel, checkpoint: original}})
			if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, rel), []byte("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"A\"}}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			digest, err := sessionTranscriptDigest(dir, rel)
			if err != nil {
				t.Fatal(err)
			}
			ref, _ := conversationSessionRef(m.RepoKey, "main", "alpha", digest)
			id := memoryJobID(m.RepoKey, ref, digest, memoryJobKindProjection)
			read := func() memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			manifest := func() *exportManifest {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			checkpoint := func(cp string) {
				t.Helper()
				m := manifest()
				m.Sources.Sessions.Sessions[0].LatestCheckpoint = cp
				if err := writeBrainManifestAndReadme(dir, *m); err != nil {
					t.Fatal(err)
				}
			}
			run := func(ctx context.Context, clock func() time.Time, args ...string) {
				t.Helper()
				o := opts
				o.Now = clock
				cmd := NewRootCommand(o)
				cmd.SetContext(ctx)
				out, stderr, err := executeSplit(t, cmd, args...)
				if err != nil {
					t.Fatalf("%v: %v, %s, %s", args, err, out, stderr)
				}
				if args[1] == "worker" {
					var stats memoryWorkerStats
					if err := json.Unmarshal([]byte(out), &stats); err != nil || stats.AlreadyActive || stats.Paused || stats.PrepassFailed {
						t.Fatalf("inactive worker: %s, %v", out, err)
					}
				}
			}
			at := func(tm time.Time, args ...string) { run(context.Background(), func() time.Time { return tm }, args...) }
			prepass, launch, write := memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile
			t.Cleanup(func() {
				memoryWorkerPrepass, memoryWorkerLaunchAfter, historyProjectionWriteFile = prepass, launch, write
			})
			memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
			memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
			writes := 0
			count := func(dir string, path string, data []byte, mode os.FileMode) error {
				err := write(dir, path, data, mode)
				if err == nil && path == bmanifest.FileName {
					writes++
				}
				return err
			}
			historyProjectionWriteFile = count
			publishedAt := start
			if backwards {
				publishedAt = start.Add(time.Hour)
			}
			at(publishedAt, "refresh", "history")
			old := manifest().Sources.History
			proofs, current := loadProjectionState(dir, old)
			receipt, ok := proofs.receiptFor(ref)
			if !current || !ok || receipt.InputDigest != digest || !receipt.CompletedAt.Equal(publishedAt) || writes != 1 {
				t.Fatalf("original receipt: %+v, writes=%d", receipt, writes)
			}
			checkpoint("bbb222bbb222")
			claimAt := start.Add(time.Minute)
			sampleAt := claimAt.Add(time.Minute)
			requestAt := sampleAt.Add(time.Second)
			if backwards {
				requestAt = claimAt.Add(time.Second)
			}
			var originalOwner string
			cancel := func() {
				t.Helper()
				at(requestAt, "memory", "cancel", id, "--json")
				r, err := loadMemoryCancellationRequest(dir, id)
				if err != nil || r == nil || !r.RequestedAt.Equal(requestAt) || read().OwnerToken != originalOwner {
					t.Fatalf("original owner's cancel was not acknowledged: %+v, %v", r, err)
				}
			}
			func() {
				exit := new(int)
				defer func() {
					historyProjectionWriteFile = count
					if p := recover(); p != exit {
						t.Fatalf("owner did not exit before publication: %v", p)
					}
				}()
				historyProjectionWriteFile = func(string, string, []byte, os.FileMode) error {
					j := read()
					if j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != 1 {
						t.Fatalf("fixture has no original claim: %+v", j)
					}
					originalOwner = j.OwnerToken
					if backwards {
						cancel()
					}
					panic(exit)
				}
				at(claimAt, "memory", "worker", "--once")
			}()
			abandoned := read()
			if abandoned.OwnerToken != originalOwner || abandoned.State != memoryJobStateRunning || writes != 1 {
				t.Fatalf("interrupted claim: %+v writes=%d", abandoned, writes)
			}
			if backwards {
				// Restore only the catalog. The exact old generation is current again.
				checkpoint(original)
				active := manifest().Sources.History
				state, current := loadProjectionState(dir, active)
				got, ok := state.receiptFor(ref)
				if !current || !ok || got.InputDigest != digest || !got.CompletedAt.Equal(publishedAt) ||
					!got.CompletedAt.After(sampleAt) || active.ProjectionStatePath != old.ProjectionStatePath || active.ProjectionStateDigest != old.ProjectionStateDigest {
					t.Fatalf("old receipt was not reactivated after clock correction: %+v", got)
				}
				at(sampleAt, "memory", "worker", "--once")
			} else {
				var sampled, inserted atomic.Bool
				clock := func() time.Time {
					if inserted.Load() {
						return requestAt.Add(time.Second)
					}
					if cancellationProbeStack(".runMemoryProjectionLaneWithClock") {
						sampled.Store(true)
					}
					return sampleAt
				}
				// The worker's context is checked at write admission BEFORE taking
				// the admission or writer lock. Run the real foreground cancel here.
				// It obtains/releases the actual write lock while A still owns its row.
				ctx := cancellationAdmissionContext{Context: context.Background(), check: func() {
					if !cancellationProbeStack(".runMemoryProjectionLaneWithClock") || !cancellationProbeStack(".acquirePriorityBrainWriteLock") || !inserted.CompareAndSwap(false, true) {
						return
					}
					if !sampled.Load() {
						t.Fatal("foreground cancellation reached write admission before the takeover clock sample")
					}
					cancel()
				}}
				run(ctx, clock, "memory", "worker", "--once")
				if !inserted.Load() {
					t.Fatal("foreground operation never reached the takeover lock window")
				}
			}
			after := read()
			request, err := loadMemoryCancellationRequest(dir, id)
			if after.State != memoryJobStateCancelled || after.Attempt != abandoned.Attempt || after.OwnerToken != "" ||
				after.CancelRequestedAt == nil || !after.CancelRequestedAt.Equal(requestAt) || after.FinishedAt == nil ||
				after.FinishedAt.Before(requestAt) || request != nil || err != nil || writes != 1 {
				t.Errorf("takeover lost cancellation without a publication: row=%+v request=%+v err=%v writes=%d", after, request, err, writes)
			}
			if !backwards {
				later := requestAt.Add(time.Minute)
				at(later, "refresh", "history")
				state, current := loadProjectionState(dir, manifest().Sources.History)
				got, ok := state.receiptFor(ref)
				if !current || !ok || got.InputDigest != digest || !got.CompletedAt.Equal(later) ||
					after.FinishedAt == nil || !got.CompletedAt.After(*after.FinishedAt) || !got.CompletedAt.After(requestAt) || writes != 2 {
					t.Fatalf("independent publication did not follow both operations: %+v, writes=%d", got, writes)
				}
				at(later.Add(time.Minute), "memory", "reconcile", "--json")
				final := read()
				if final.State != memoryJobStateComplete || final.Attempt != abandoned.Attempt || final.OwnerToken != "" || writes != 2 {
					t.Errorf("later publication did not settle the original attempt: %+v, writes=%d", final, writes)
				}
			}
			t.Logf("claimed owner=%s attempt=%d; cancelled at %v; takeover state=%s finished=%v; final=%s writes=%d",
				originalOwner, abandoned.Attempt, requestAt, after.State, after.FinishedAt, read().State, writes)
		})
	}
}
