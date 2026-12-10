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

	for _, stage := range []string{"published replacement", "queued replacement"} {
		t.Run(stage, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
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
				if err != nil || json.Unmarshal([]byte(out), &stats) != nil || stats.PrepassFailed {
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
			write("alpha", "replacement input")
			if stage == "published replacement" {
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
				t.Fatalf("restoration wrote the projection manifest %d times, want %d", manifestWrites, wantWrites)
			}
			state, _ := loadProjectionState(dir, load().Sources.History)
			if r, ok := state.receiptFor(a.SessionRef); !ok || r.InputDigest != a.InputDigest {
				t.Fatalf("active receipt after restoration = %+v (present=%v), want %q", r, ok, a.InputDigest)
			}
			if b := job(displaced.JobID); b.State != memoryJobStateSuperseded || (stage == "queued replacement" && b.Attempt != 0) {
				t.Fatalf("obsolete replacement not retired without running: %+v", b)
			}
			m = load()
			changed := m.Sources.History.IndexPath != active
			if stage == "published replacement" && (stats.JobsCompleted != 1 || !changed) {
				t.Fatalf("restored canonical input remained stalled: %+v, generation changed=%v", stats, changed)
			}
			if stage == "queued replacement" && (changed || job(displaced.JobID).Attempt != displaced.Attempt) {
				t.Fatalf("queued replacement was processed after its input disappeared: %+v, generation changed=%v", stats, changed)
			}
			s, current := loadProjectionState(dir, m.Sources.History)
			r, ok := s.receiptFor(a.SessionRef)
			if !current || !ok || r.InputDigest != a.InputDigest || job(a.JobID).State != memoryJobStateComplete || job(displaced.JobID).State != memoryJobStateSuperseded {
				t.Fatalf("restored proof or job state is wrong: %+v, restored=%+v, displaced=%+v", r, job(a.JobID), job(displaced.JobID))
			}
			if p := job(peer.JobID); p.Attempt != peer.Attempt || p.FinishedAt == nil || !p.FinishedAt.Equal(*peer.FinishedAt) {
				t.Fatalf("healthy peer reprocessed: %+v -> %+v", peer, p)
			}
			before := manifestWrites
			if s := worker(); s.JobsCompleted != 0 || manifestWrites != before || load().Sources.History.IndexPath != m.Sources.History.IndexPath {
				t.Fatalf("idle replay replaced the restored projection: %+v", s)
			}
		})
	}
}
