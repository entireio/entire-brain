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

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestMemoryWorkerRestoresInputAcrossCheckpointAdvances(t *testing.T) {
	// The checkpoint fixture invokes real Git. Ignore host repository routing
	// and keep every Git operation, export and worker run in disposable storage.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_") {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("ENTIRE_BRAIN_NO_EGRESS", "1")
	opts, repo, git := vanishedCacheFixture(t)
	now := opts.Now()
	opts.Now = func() time.Time { return now }
	launch := memoryWorkerLaunchAfter
	memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
	t.Cleanup(func() { memoryWorkerLaunchAfter = launch })
	storage, err := repoStoragePaths(context.Background(), opts.Runner, opts.Env, repo)
	if err != nil {
		t.Fatal(err)
	}
	cmd := func(args ...string) string {
		t.Helper()
		out, stderr, err := executeSplit(t, NewRootCommand(opts), args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s\n%s", args, err, out, stderr)
		}
		return out
	}
	worker := func() memoryWorkerStats {
		t.Helper()
		var stats memoryWorkerStats
		if err := json.Unmarshal([]byte(cmd("memory", "worker", "--once")), &stats); err != nil || stats.AlreadyActive || stats.PrepassFailed || stats.Paused {
			t.Fatalf("worker did not run: %+v, %v", stats, err)
		}
		return stats
	}
	const healthy, changed = "session-alive", "session-gone"
	const a = vanishedCacheTranscript
	const b = a + "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"new checkpoint\"}}\n"
	digest := func(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }
	shaA, shaB, shaPeer := digest([]byte(a)), digest([]byte(b)), digest([]byte(conversationClaudeFixture))
	type observed struct {
		peer, a, b              memoryJob
		peerReceipt, changedSum string
		activePath, receiptHash string
		current                 bool
	}
	writes := 0
	realWrite := historyProjectionWriteFile
	historyProjectionWriteFile = func(dir, rel string, data []byte, mode os.FileMode) error {
		err := realWrite(dir, rel, data, mode)
		if err == nil && rel == bmanifest.FileName {
			writes++
		}
		return err
	}
	t.Cleanup(func() { historyProjectionWriteFile = realWrite })
	manifest := func() *exportManifest {
		t.Helper()
		m, err := bmanifest.Load(storage.BrainDir)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	observe := func(stage string, publicationsBefore int, stats memoryWorkerStats) observed {
		t.Helper()
		var rows struct{ Jobs []memoryJob }
		if err := json.Unmarshal([]byte(cmd("memory", "jobs", "--json")), &rows); err != nil {
			t.Fatal(err)
		}
		var o observed
		for _, j := range rows.Jobs {
			switch {
			case j.SessionID == healthy && j.InputDigest == shaPeer:
				o.peer = j
			case j.SessionID == changed && j.InputDigest == shaA:
				o.a = j
			case j.SessionID == changed && j.InputDigest == shaB:
				o.b = j
			default:
				t.Fatalf("%s: unexpected job %+v", stage, j)
			}
		}
		h := manifest().Sources.History
		if h == nil {
			t.Fatalf("%s: no published history", stage)
		}
		o.activePath, o.receiptHash = h.ProjectionStatePath, h.ProjectionStateDigest
		raw, err := os.ReadFile(filepath.Join(storage.BrainDir, filepath.FromSlash(o.activePath)))
		if err != nil || digest(raw) != o.receiptHash {
			t.Fatalf("%s: active receipt bytes disagree with manifest: %v", stage, err)
		}
		var proof projectionState
		if err := json.Unmarshal(raw, &proof); err != nil || len(proof.Sessions) != 2 {
			t.Fatalf("%s: expected two session receipts: %+v, %v", stage, proof, err)
		}
		for _, r := range proof.Sessions {
			switch r.SessionID {
			case healthy:
				o.peerReceipt = r.InputDigest
			case changed:
				o.changedSum = r.InputDigest
			}
		}
		_, o.current = loadProjectionState(storage.BrainDir, h)
		t.Logf("phase=%s peer={id=%s state=%s attempt=%d finish=%v receipt=%s} A={id=%s state=%s attempt=%d finish=%v} B={id=%s state=%s attempt=%d finish=%v} scopeReceipt=%s current=%t completed=%d publications=%d total=%d",
			stage, o.peer.JobID, o.peer.State, o.peer.Attempt, o.peer.FinishedAt, o.peerReceipt,
			o.a.JobID, o.a.State, o.a.Attempt, o.a.FinishedAt, o.b.JobID, o.b.State, o.b.Attempt, o.b.FinishedAt,
			o.changedSum, o.current, stats.JobsCompleted, writes-publicationsBefore, writes)
		return o
	}
	checkpoint := func(cp, at, body string) {
		t.Helper()
		root := checkpointPath(cp)
		files := map[string]string{
			root + "/metadata.json":   `{"branch":"main","sessions":[{"metadata":"/` + root + `/0/metadata.json","transcript":"/` + root + `/0/full.jsonl"}]}`,
			root + "/0/metadata.json": `{"checkpoint_id":"` + cp + `","session_id":"session-gone","branch":"main","created_at":"` + at + `"}`,
			root + "/0/full.jsonl":    body,
		}
		for name, contents := range files {
			path := filepath.Join(repo, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		git("add", root)
		git("-c", "commit.gpgsign=false", "commit", "-qm", "advance one checkpoint")
		git("update-ref", v1MainRef, "HEAD")
		cmd("refresh", "sessions")
		seen := map[string]string{}
		for _, s := range manifest().Sources.Sessions.Sessions {
			seen[s.SessionID] = s.LatestCheckpoint
		}
		if len(seen) != 2 || seen[healthy] != "aaa111aaa111" || seen[changed] != cp {
			t.Fatalf("checkpoint advance did not select the intended inputs: %v", seen)
		}
	}
	sameJob := func(before, after memoryJob) bool {
		return before.JobID != "" && before.JobID == after.JobID && before.State == after.State &&
			before.Attempt == after.Attempt && before.FinishedAt != nil && after.FinishedAt != nil && before.FinishedAt.Equal(*after.FinishedAt)
	}
	cmd("refresh", "sessions")
	initial := observe("initial-A", 0, worker())
	if initial.peer.State != memoryJobStateComplete || initial.a.State != memoryJobStateComplete || initial.b.JobID != "" ||
		initial.peer.Attempt != 1 || initial.a.Attempt != 1 || initial.peer.FinishedAt == nil || initial.a.FinishedAt == nil ||
		initial.peerReceipt != shaPeer || initial.changedSum != shaA || !initial.current || writes != 1 {
		t.Fatalf("failed to establish A + healthy peer: %+v, publications %d", initial, writes)
	}
	prev := initial
	for _, step := range []struct{ label, cp, at, body, wantDigest string }{
		{"A-to-B", "ccc333ccc333", "2026-01-03T00:00:00Z", b, shaB},
		{"B-to-A", "ddd444ddd444", "2026-01-04T00:00:00Z", a, shaA},
	} {
		startWrites := writes
		now = now.Add(time.Hour)
		checkpoint(step.cp, step.at, step.body)
		cmd("memory", "reconcile")
		prepared := observe(step.label+"-reconciled", startWrites, memoryWorkerStats{})
		if prepared.activePath != prev.activePath || prepared.receiptHash != prev.receiptHash || prepared.current || writes != startWrites {
			t.Errorf("%s: expected original generation with stale catalog before work", step.label)
		}
		current := observe(step.label+"-worked", startWrites, worker())
		if !current.current || current.changedSum != step.wantDigest || current.peerReceipt != shaPeer || writes != startWrites+1 {
			t.Errorf("%s: expected exact active receipts and one publication", step.label)
		}
		// A catalog-wide checkpoint change can invalidate every receipt.
		// Pinned upstream reclaimed this peer once per advance; keep its
		// input, identity and completed state without charging it more.
		if current.peer.JobID != initial.peer.JobID || current.peer.InputDigest != shaPeer ||
			current.peer.State != memoryJobStateComplete || current.peer.Attempt < prev.peer.Attempt ||
			current.peer.Attempt > prev.peer.Attempt+1 {
			t.Errorf("%s: healthy peer exceeded the baseline claim count: %+v", step.label, current.peer)
		}
		if current.a.JobID != initial.a.JobID || (prev.b.JobID != "" && current.b.JobID != prev.b.JobID) {
			t.Errorf("%s: a digest changed its job identity", step.label)
		}
		if step.body == b && (current.a.State != memoryJobStateSuperseded || current.b.State != memoryJobStateComplete || current.b.Attempt != 1) {
			t.Errorf("%s: B did not replace A cleanly", step.label)
		}
		if step.body == a && (current.a.State != memoryJobStateComplete || current.a.Attempt != initial.a.Attempt+1 || current.b.State != memoryJobStateSuperseded) {
			t.Errorf("%s: original A job did not settle its restored input", step.label)
		}
		prev = current
	}
	startWrites := writes
	now = now.Add(time.Hour)
	idleStats := worker()
	idle := observe("idle", startWrites, idleStats)
	if idleStats.JobsCompleted != 0 || writes != startWrites || !idle.current || idle.activePath != prev.activePath || idle.receiptHash != prev.receiptHash ||
		idle.changedSum != shaA || idle.peerReceipt != shaPeer || !sameJob(prev.peer, idle.peer) || !sameJob(prev.a, idle.a) || !sameJob(prev.b, idle.b) {
		t.Error("idle pass changed a settled job or published generation")
	}
}
