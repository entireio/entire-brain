package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestWorkerReopensRestoredSupersededProjection(t *testing.T) {
	// The fixture supplies the exported transcripts directly. Exercise the real
	// command, coordinator, reconciliation, and generation writes on every pass.
	prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
	memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })

	for _, stage := range []string{"published replacement", "queued replacement", "published replacement after clock rollback"} {
		t.Run(stage, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			published := stage != "queued replacement"
			rolledBack := stage == "published replacement after clock rollback"
			early := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
			late := early.Add(time.Hour)
			if rolledBack {
				opts.Now = func() time.Time { return late }
			}
			load := func() *exportManifest {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			write := func(id, text string) {
				t.Helper()
				data := []byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + text + `"}]}}` + "\n")
				if err := os.WriteFile(filepath.Join(dir, "sessions", id+".jsonl"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			worker := func() memoryWorkerStats {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(opts), "memory", "worker", "--once")
				var stats memoryWorkerStats
				if err != nil || json.Unmarshal([]byte(out), &stats) != nil || stats.PrepassFailed || stats.AlreadyActive || stats.Paused {
					t.Fatalf("worker: %v, stdout %s, stderr %s", err, out, stderr)
				}
				return stats
			}
			job := func(id string) memoryJob {
				t.Helper()
				j, err := memoryJobByID(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			m := load()
			if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"alpha", "peer"} {
				write(id, id)
				m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, exportSession{SessionID: id, Branch: "main", TranscriptPath: "sessions/" + id + ".jsonl", CreatedAt: m.GeneratedAt})
			}
			if err := writeBrainManifestAndReadme(dir, *m); err != nil {
				t.Fatal(err)
			}
			if stats := worker(); stats.JobsCompleted != 2 {
				t.Fatalf("initial jobs: %+v", stats)
			}
			initial := map[string]memoryJob{}
			for _, j := range loadMemoryJobs(dir) {
				initial[j.SessionID] = j
			}
			a, peer := initial["alpha"], initial["peer"]
			if a.State != memoryJobStateComplete || peer.State != memoryJobStateComplete || peer.FinishedAt == nil {
				t.Fatalf("initial jobs: %+v", initial)
			}
			if rolledBack {
				// This AvailableAt was consumed by a real successful claim at T+1h.
				// It is neither an outstanding retry delay nor pending authorization.
				state, current := loadProjectionState(dir, load().Sources.History)
				proof, ok := state.receiptFor(a.SessionRef)
				if !current || !ok || proof.InputDigest != a.InputDigest || !proof.CompletedAt.Equal(late) ||
					a.Attempt != 1 || a.Error != nil || a.StartedAt == nil || !a.StartedAt.Equal(late) ||
					a.FinishedAt == nil || !a.FinishedAt.Equal(late) || !a.AvailableAt.Equal(late) {
					t.Fatalf("missing claimed and published A at T+1h: job=%+v proof=%+v", a, proof)
				}
				opts.Now = func() time.Time { return early }
			}
			write("alpha", "replacement input")
			if published {
				if stats := worker(); stats.JobsCompleted != 1 {
					t.Fatalf("new input did not complete: %+v", stats)
				}
			} else if out, err := execute(t, NewRootCommand(opts), "memory", "reconcile"); err != nil {
				t.Fatalf("queue replacement: %v %s", err, out)
			}
			if j := job(a.JobID); j.State != memoryJobStateSuperseded {
				t.Fatalf("previous input was not superseded: %+v", j)
			}
			var displaced memoryJob
			for _, j := range loadMemoryJobs(dir) {
				if j.SessionRef == a.SessionRef && j.InputDigest != a.InputDigest {
					displaced = j
				}
			}
			if displaced.JobID == "" || (stage == "queued replacement" && displaced.State != memoryJobStatePending) {
				t.Fatalf("replacement job: %+v", displaced)
			}
			if rolledBack && (displaced.State != memoryJobStateComplete || displaced.Attempt != 1 ||
				displaced.FinishedAt == nil || !displaced.FinishedAt.Equal(early)) {
				t.Fatalf("B did not publish at the corrected clock: %+v", displaced)
			}
			requireReceipt := func(j memoryJob) {
				t.Helper()
				s, current := loadProjectionState(dir, load().Sources.History)
				r, ok := s.receiptFor(j.SessionRef)
				if !current || !ok || r.InputDigest != j.InputDigest {
					t.Fatalf("receipt for %s: %+v, current=%t, want digest %s", j.JobID, r, current, j.InputDigest)
				}
			}
			if stage == "queued replacement" {
				requireReceipt(a)
			} else {
				requireReceipt(displaced)
			}
			requireReceipt(peer)
			active := load().Sources.History.IndexPath
			manifestWrites := 0
			originalWrite := historyProjectionWriteFile
			historyProjectionWriteFile = func(outputDir, rel string, data []byte, mode os.FileMode) error {
				err := originalWrite(outputDir, rel, data, mode)
				if err == nil && rel == bmanifest.FileName {
					manifestWrites++
				}
				return err
			}
			t.Cleanup(func() { historyProjectionWriteFile = originalWrite })
			write("alpha", "alpha")
			stats := worker()
			wantWrites := 1
			if stage == "queued replacement" {
				wantWrites = 0
			}
			if manifestWrites != wantWrites {
				t.Fatalf("restoration wrote the projection manifest %d times, want %d; current A=%+v, now=%v", manifestWrites, wantWrites, job(a.JobID), opts.Now())
			}
			requireReceipt(a)
			requireReceipt(peer)
			restored, obsolete := job(a.JobID), job(displaced.JobID)
			if restored.State != memoryJobStateComplete || obsolete.State != memoryJobStateSuperseded {
				t.Fatalf("restored job=%+v, obsolete job=%+v", restored, obsolete)
			}
			if stage == "queued replacement" && (obsolete.Attempt != 0 || restored.Attempt != a.Attempt) {
				t.Fatalf("current proof should settle without a claim: restored=%+v, obsolete=%+v", restored, obsolete)
			}
			m = load()
			changed := m.Sources.History.IndexPath != active
			if published && (stats.JobsCompleted != 1 || !changed || restored.Attempt != a.Attempt+1) {
				t.Fatalf("restored canonical input remained stalled: %+v, generation changed=%v", stats, changed)
			}
			if rolledBack && (restored.FinishedAt == nil || !restored.FinishedAt.Equal(early) || restored.OwnerToken != "") {
				t.Fatalf("A did not settle in the first pass at the corrected clock: %+v", restored)
			}
			if p := job(peer.JobID); p.State != memoryJobStateComplete || p.Attempt != peer.Attempt || p.FinishedAt == nil || !p.FinishedAt.Equal(*peer.FinishedAt) {
				t.Fatalf("healthy peer reprocessed: %+v -> %+v", peer, p)
			}
			// The three exact IDs have been read above. Any extra row is a duplicate.
			if jobs := loadMemoryJobs(dir); len(jobs) != 3 {
				t.Fatalf("restoration created extra jobs: %+v", jobs)
			}
			before := manifestWrites
			if s := worker(); s.JobsCompleted != 0 || manifestWrites != before || load().Sources.History.IndexPath != m.Sources.History.IndexPath {
				t.Fatalf("idle replay replaced the restored projection: %+v", s)
			}
		})
	}
}
