package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// TestMemoryReconcileRepeatedRestoration covers returning to a digest more than
// once: a finished last attempt must stay proven, and an unreadable-source
// diagnostic must reappear when the same unreadable input returns.
func TestMemoryReconcileRepeatedRestoration(t *testing.T) {
	prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
	memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })

	input := func(text string) []byte {
		return []byte(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + text + `"}]}}` + "\n")
	}
	setup := func(t *testing.T) (Options, string, func(string, []byte), func(...string)) {
		t.Helper()
		opts, dir := memoryAdminCommandFixture(t)
		m, err := bmanifest.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
			t.Fatal(err)
		}
		m.Sources.Sessions.Sessions = append(m.Sources.Sessions.Sessions, exportSession{SessionID: "alpha", Branch: "main", TranscriptPath: "sessions/alpha.jsonl", CreatedAt: m.GeneratedAt})
		if err := writeBrainManifestAndReadme(dir, *m); err != nil {
			t.Fatal(err)
		}
		write := func(name string, data []byte) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, "sessions", name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		run := func(args ...string) {
			t.Helper()
			if out, stderr, err := executeSplit(t, NewRootCommand(opts), args...); err != nil {
				t.Fatalf("%v: %v %s %s", args, err, out, stderr)
			}
		}
		return opts, dir, write, run
	}

	t.Run("finished last attempt survives repeated restoration", func(t *testing.T) {
		_, dir, write, run := setup(t)
		write("alpha.jsonl", input("alpha"))
		run("memory", "worker", "--once")
		var a memoryJob
		for _, j := range loadMemoryJobs(dir) {
			a = j
		}
		a.Attempt = memoryJobMaxAttempts
		if err := saveMemoryJob(dir, a); err != nil {
			t.Fatal(err)
		}
		write("alpha.jsonl", input("replacement input"))
		run("memory", "worker", "--once")
		write("alpha.jsonl", input("alpha"))
		run("memory", "reconcile")
		write("alpha.jsonl", input("replacement input"))
		run("memory", "reconcile")
		write("alpha.jsonl", input("alpha"))
		run("memory", "worker", "--once")
		got, err := memoryJobByID(dir, a.JobID)
		if err != nil || got.State != memoryJobStateComplete || got.Attempt != memoryJobMaxAttempts+1 {
			t.Fatalf("restored A was parked instead of rerun: %+v %v", got, err)
		}
	})

	t.Run("unreadable source diagnostic returns", func(t *testing.T) {
		_, dir, write, run := setup(t)
		write("alpha.jsonl", input("alpha"))
		run("memory", "worker", "--once")
		point := func(name string) {
			t.Helper()
			m, err := bmanifest.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			m.Sources.Sessions.Sessions[0].TranscriptPath = "sessions/" + name
			if err := writeBrainManifestAndReadme(dir, *m); err != nil {
				t.Fatal(err)
			}
		}
		invalid := func() []memoryJob {
			var out []memoryJob
			for _, j := range loadMemoryJobs(dir) {
				if j.Error != nil && j.Error.Code == "memory_source_unreadable" {
					out = append(out, j)
				}
			}
			return out
		}
		point("missing.jsonl")
		run("memory", "reconcile")
		if got := invalid(); len(got) != 1 || got[0].State != memoryJobStateInvalid {
			t.Fatalf("unreadable source not diagnosed: %+v", got)
		}
		point("alpha.jsonl")
		run("memory", "reconcile")
		point("missing.jsonl")
		run("memory", "reconcile")
		if got := invalid(); len(got) != 1 || got[0].State != memoryJobStateInvalid {
			t.Fatalf("unreadable diagnostic lost after restoration: %+v", got)
		}
	})
}
