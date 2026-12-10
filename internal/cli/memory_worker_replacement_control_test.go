package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// TestWorkerReplacementReceiptControl is the passing control for
// TestWorkerReopensRestoredSupersededProjection. It stops before A is restored
// and proves both receipt histories from the active projection, with expected
// digests derived from the synthetic input bytes.
func TestWorkerReplacementReceiptControl(t *testing.T) {
	prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
	memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })

	for _, stage := range []string{"published replacement", "queued replacement"} {
		t.Run(stage, func(t *testing.T) {
			opts, dir := memoryAdminCommandFixture(t)
			input := func(text string) []byte {
				return []byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + text + `"}]}}` + "\n")
			}
			digestOf := func(b []byte) string {
				sum := sha256.Sum256(b)
				return "sha256:" + hex.EncodeToString(sum[:])
			}
			write := func(id string, data []byte) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "sessions", id+".jsonl"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			worker := func() memoryWorkerStats {
				t.Helper()
				out, stderr, err := executeSplit(t, NewRootCommand(opts), "memory", "worker", "--once")
				var stats memoryWorkerStats
				if err != nil || json.Unmarshal([]byte(out), &stats) != nil || stats.PrepassFailed || stats.Paused || stats.AlreadyActive {
					t.Fatalf("worker: %v, stdout %s, stderr %s", err, out, stderr)
				}
				return stats
			}
			activeDigest := func(ref string) string {
				t.Helper()
				m, err := bmanifest.Load(dir)
				if err != nil {
					t.Fatal(err)
				}
				s, current := loadProjectionState(dir, m.Sources.History)
				r, ok := s.receiptFor(ref)
				if !current || !ok {
					t.Fatalf("no current receipt for %s (current=%v)", ref, current)
				}
				return r.InputDigest
			}

			m, err := bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			inputA, inputB := input("alpha"), input("replacement input")
			for _, id := range []string{"alpha", "peer"} {
				write(id, input(id))
				m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, exportSession{SessionID: id, Branch: "main", TranscriptPath: "sessions/" + id + ".jsonl", CreatedAt: m.GeneratedAt})
			}
			if err := writeBrainManifestAndReadme(dir, *m); err != nil {
				t.Fatal(err)
			}
			if stats := worker(); stats.JobsCompleted != 2 {
				t.Fatalf("initial jobs: %+v", stats)
			}
			var a memoryJob
			for _, j := range loadMemoryJobs(dir) {
				if j.SessionID == "alpha" {
					a = j
				}
			}
			if a.JobID == "" || a.State != memoryJobStateComplete || a.InputDigest != digestOf(inputA) || activeDigest(a.SessionRef) != digestOf(inputA) {
				t.Fatalf("A history not established: %+v", a)
			}

			write("alpha", inputB)
			if stage == "published replacement" {
				if stats := worker(); stats.JobsCompleted != 1 {
					t.Fatalf("B did not complete: %+v", stats)
				}
			} else if out, err := execute(t, NewRootCommand(opts), "memory", "reconcile"); err != nil {
				t.Fatalf("queue B: %v %s", err, out)
			}

			var b memoryJob
			for _, j := range loadMemoryJobs(dir) {
				if j.SessionRef == a.SessionRef && j.InputDigest != a.InputDigest {
					b = j
				}
			}
			if b.InputDigest != digestOf(inputB) {
				t.Fatalf("B job has wrong digest: %+v", b)
			}
			gotA, err := memoryJobByID(dir, a.JobID)
			if err != nil || gotA.State != memoryJobStateSuperseded {
				t.Fatalf("A should be superseded: %+v, %v", gotA, err)
			}
			if stage == "published replacement" {
				if b.State != memoryJobStateComplete || activeDigest(a.SessionRef) != digestOf(inputB) {
					t.Fatalf("B not published: %+v active=%s", b, activeDigest(a.SessionRef))
				}
			} else if b.State != memoryJobStatePending || b.Attempt != 0 || activeDigest(a.SessionRef) != digestOf(inputA) {
				t.Fatalf("B not queued with A's receipt still current: %+v active=%s", b, activeDigest(a.SessionRef))
			}
		})
	}
}
