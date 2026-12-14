package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestWorkerRecoversAbandonedProjectionCancellation(t *testing.T) {
	for _, scenario := range []string{"restore A and repeat cancel", "B independently published", "legacy superseded cancellation", "legacy first claim without repeat", "legacy final claim without repeat", "corrupt marker leaves peer eligible", "malformed marker with shared proof", "malformed marker on later reclaim"} {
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
			wantAttempt := 1
			if scenario == "legacy final claim without repeat" {
				// Restore an eligible fourth-attempt row. Its next real claim
				// delivers the acknowledged cancellation on the final attempt.
				command("memory", "reconcile")
				queued := job()
				if queued.State != memoryJobStatePending {
					t.Fatalf("B was not pending: %+v", queued)
				}
				queued.Attempt = memoryJobMaxAttempts - 1
				if err := saveMemoryJob(dir, queued); err != nil {
					t.Fatal(err)
				}
				wantAttempt = memoryJobMaxAttempts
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
					if j := job(); j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != wantAttempt {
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
			// Count successful replacements of the active manifest, including
			// rewrites that would leave the same generation pointer or receipts.
			write := historyProjectionWriteFile
			t.Cleanup(func() { historyProjectionWriteFile = write })
			publications := 0
			historyProjectionWriteFile = func(d, rel string, data []byte, mode os.FileMode) error {
				err := write(d, rel, data, mode)
				if err == nil && d == dir && rel == bmanifest.FileName {
					publications++
				}
				return err
			}
			checkWrites := func(phase string, want int) {
				t.Helper()
				if publications != want {
					t.Fatalf("%s published %d times, want %d", phase, publications, want)
				}
				publications = 0
			}
			if strings.HasPrefix(scenario, "legacy ") {
				legacy, accepted := job(), request()
				c := input("new C")
				command("memory", "reconcile")
				// Pinned upstream could supersede running B here while keeping
				// its acknowledged sidecar. Reproduce the old row without any
				// post-upgrade transition metadata.
				legacy.State, legacy.OwnerToken, legacy.HeartbeatAt = memoryJobStateSuperseded, "", nil
				legacy.ClaimProjection, legacy.SupersededFrom = "", ""
				legacy.CancelProjection, legacy.RetryDeferred = nil, nil
				legacy.FinishedAt, legacy.Error = &now, nil
				if err := saveMemoryJob(dir, legacy); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(request(), accepted) {
					t.Fatal("legacy fixture lost the original acknowledged marker")
				}
				if scenario == "legacy superseded cancellation" {
					command("memory", "cancel", id, "--json")
					if j := job(); j.Attempt != wantAttempt || (j.State != memoryJobStateCancelled && !reflect.DeepEqual(request(), accepted)) {
						t.Errorf("repeat cancel discarded the acknowledged legacy request: %+v", j)
					}
				}
				runMemoryProjectionLaneTest(t, dir, now)
				checkWrites("C's first pass", 1)
				proven(c)
				input("replacement B")
				now = now.Add(24 * time.Hour)
				stats := runMemoryProjectionLaneTest(t, dir, now)
				if j := job(); stats.JobsCompleted != 0 || j.Attempt != wantAttempt || j.State != memoryJobStateCancelled || request() != nil {
					t.Errorf("legacy cancellation did not survive B's return: %+v, %+v", j, stats)
				}
				checkWrites("cancelled B returns", 0)
				proven(c)
				runMemoryProjectionLaneTest(t, dir, now)
				checkWrites("idle after B's cancellation", 0)
				return
			}
			if scenario == "corrupt marker leaves peer eligible" || strings.HasPrefix(scenario, "malformed marker") {
				current, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				const peerPath = "sessions/peer.jsonl"
				peerData := []byte(`{"type":"user","message":{"role":"user","content":"independent peer"}}` + "\n")
				if err := os.WriteFile(filepath.Join(dir, peerPath), peerData, 0o600); err != nil {
					t.Fatal(err)
				}
				current.Sources.Sessions.Sessions = append(current.Sources.Sessions.Sessions, exportSession{SessionID: "peer", Branch: "main", TranscriptPath: peerPath, CreatedAt: now})
				if err := writeBrainManifestAndReadme(dir, *current); err != nil {
					t.Fatal(err)
				}
				command("memory", "reconcile")
				peerDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(peerData))
				peerRef, _ := conversationSessionRef(m.RepoKey, "main", "peer", peerDigest)
				peerID := memoryJobID(m.RepoKey, peerRef, peerDigest, memoryJobKindProjection)
				peer, err := memoryJobByID(dir, peerID)
				if err != nil || peer.State != memoryJobStatePending || job().State != memoryJobStateRunning {
					t.Fatalf("missing eligible peer or abandoned claim: %+v, %+v, %v", peer, job(), err)
				}
				if scenario == "corrupt marker leaves peer eligible" {
					input("new C")
				}
				marker := filepath.Join(dir, filepath.FromSlash(memoryCancellationRel(id)))
				validMarker, err := os.ReadFile(marker)
				if err != nil {
					t.Fatal(err)
				}
				const damaged = "{"
				if err := os.WriteFile(marker, []byte(damaged), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := loadMemoryCancellationRequest(dir, id); err == nil {
					t.Fatal("damaged marker still decoded")
				}

				// The normal worker entry point closes the coordinator and leaves
				// only durable status for the next process.
				prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
				memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
				memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
				t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })
				worker := func() memoryWorkerStats {
					t.Helper()
					out, stderr, err := executeSplit(t, NewRootCommand(opts), "memory", "worker", "--once")
					var stats memoryWorkerStats
					if err != nil || json.Unmarshal([]byte(out), &stats) != nil || stats.Paused || stats.AlreadyActive || stats.PrepassFailed {
						t.Fatalf("worker pass did not run: stdout=%s stderr=%s err=%v", out, stderr, err)
					}
					return stats
				}
				markerCount := func(want int) {
					t.Helper()
					out, stderr, err := executeSplit(t, NewRootCommand(opts), "memory", "status", "--json")
					var status struct {
						Unreadable int `json:"memory_cancellation_unreadable"`
					}
					if err != nil || json.Unmarshal([]byte(out), &status) != nil || status.Unreadable != want {
						t.Fatalf("expected exactly %d unreadable cancellation markers: %s %s %v", want, out, stderr, err)
					}
				}
				checkMarkerStatus := func() {
					t.Helper()
					markerCount(1)
					// Only B's original marker changes. The healthy peer's rows
					// and all other control files remain as the worker left them.
					if err := os.WriteFile(marker, validMarker, 0o600); err != nil {
						t.Fatal(err)
					}
					markerCount(0)
					if err := os.WriteFile(marker, []byte(damaged), 0o600); err != nil {
						t.Fatal(err)
					}
					markerCount(1)
				}
				if scenario == "malformed marker on later reclaim" {
					// Capture the state of a crashed B whose receipt was published
					// before its row was settled. Recovery must retain the marker.
					if _, err := writeBrainHistoryIndexAndSourceContext(context.Background(), dir, now, nil); err != nil {
						t.Fatal(err)
					}
					checkWrites("independent B history refresh", 1)
					proven(b)
				}
				stats := worker()
				if scenario == "malformed marker on later reclaim" {
					checkWrites("settlement from published B proof", 0)
				} else {
					checkWrites("independent peer's publication", 1)
				}
				peer, err = memoryJobByID(dir, peerID)
				if err != nil || stats.JobsCompleted < 1 || peer.State != memoryJobStateComplete || (scenario != "malformed marker on later reclaim" && peer.Attempt != 1) || job().Attempt != 1 {
					t.Fatalf("damaged B marker blocked or reclaimed independent work: %+v, %+v, %v", stats, peer, err)
				}
				published, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				proof, currentProof := loadProjectionState(dir, published.Sources.History)
				peerReceipt, ok := proof.receiptFor(peerRef)
				raw, err := os.ReadFile(marker)
				if !currentProof || !ok || peerReceipt.InputDigest != peerDigest || err != nil || string(raw) != damaged {
					t.Fatalf("independent receipt or original marker not preserved: %+v, marker=%q, %v", peerReceipt, raw, err)
				}
				if scenario == "corrupt marker leaves peer eligible" {
					return
				}
				proven(b)
				if j := job(); j.State != memoryJobStateComplete || j.Attempt != 1 || j.OwnerToken != "" {
					t.Fatalf("matching published proof left B with an abandoned claim: %+v", j)
				}
				if scenario == "malformed marker with shared proof" {
					markerCount(1)
					worker()
					checkWrites("idle after shared proof", 0)
					checkMarkerStatus()
					return
				}

				input("original A")
				worker()
				checkWrites("restored A", 1)
				proven(a)
				// Queue the peer ahead of B for its final automatic claim so a
				// later marker error cannot strand an already-claimed peer.
				nextData := []byte(`{"type":"user","message":{"role":"user","content":"updated peer"}}` + "\n")
				if err := os.WriteFile(filepath.Join(dir, peerPath), nextData, 0o600); err != nil {
					t.Fatal(err)
				}
				command("memory", "reconcile")
				nextDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(nextData))
				nextID := memoryJobID(m.RepoKey, peerRef, nextDigest, memoryJobKindProjection)
				next, err := memoryJobByID(dir, nextID)
				if err != nil || next.State != memoryJobStatePending {
					t.Fatalf("missing ready peer: %+v %v", next, err)
				}
				next.Attempt = memoryJobMaxAttempts - 1
				next.AvailableAt = now.Add(-time.Minute)
				if err := saveMemoryJob(dir, next); err != nil {
					t.Fatal(err)
				}
				input("replacement B")
				stats = worker()
				checkWrites("peer's final claim", 1)
				next, err = memoryJobByID(dir, nextID)
				if err != nil || next.State != memoryJobStateComplete || next.Attempt != memoryJobMaxAttempts || stats.JobsRetried != 0 || job().Attempt != 1 {
					t.Fatalf("reopened B consumed an attempt or stranded the final peer claim: B=%+v peer=%+v worker=%+v %v", job(), next, stats, err)
				}
				proven(b)
				published, err = bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				proof, currentProof = loadProjectionState(dir, published.Sources.History)
				peerReceipt, ok = proof.receiptFor(peerRef)
				raw, err = os.ReadFile(marker)
				if !currentProof || !ok || peerReceipt.InputDigest != nextDigest || err != nil || string(raw) != damaged {
					t.Fatalf("reclaim lost the peer's proof or damaged marker: %+v %q %v", peerReceipt, raw, err)
				}
				markerCount(1)
				worker()
				checkWrites("idle after the peer's final claim", 0)
				checkMarkerStatus()
				return
			}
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
			if j := job(); restart.JobsRecovered != 1 || restart.JobsCancelled != 1 || j.State != memoryJobStateCancelled || j.Attempt != 1 || request() != nil {
				t.Fatalf("restart did not settle the abandoned cancellation: %+v, %+v", restart, j)
			}
			command("memory", "reconcile")
			proven(a)
			if j := job(); j.State != memoryJobStateCancelled || j.Attempt != 1 || request() != nil {
				t.Errorf("reconciliation lost B's outstanding cancellation: %+v", j)
			}
			command("memory", "cancel", id, "--json")
			if j := job(); j.State != memoryJobStateCancelled || j.Attempt != 1 || request() != nil {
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
