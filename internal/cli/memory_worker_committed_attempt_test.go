package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestWorkerRecoversCommittedFinalAttemptWithoutCancellation(t *testing.T) {
	checkCommittedFinalAttempt(t, "unchanged checkpoint")
}

func TestWorkerRecoversCommittedFinalAttemptAfterCheckpointAdvance(t *testing.T) {
	for _, evidence := range []string{"original receipt", "receipt bytes changed", "receipt for different input"} {
		t.Run(evidence, func(t *testing.T) { checkCommittedFinalAttempt(t, evidence) })
	}
}

func checkCommittedFinalAttempt(t *testing.T, evidence string) {
	t.Helper()
	opts, dir := memoryAdminCommandFixture(t)
	fixture, err := bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	repoKey := fixture.RepoKey
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	opts.Now = func() time.Time { return now }
	type input struct{ name, body, digest, ref, jobID string }
	makeInput := func(name, text string) input {
		body := fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", text)
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))
		ref, _ := conversationSessionRef(repoKey, "main", name, digest)
		return input{name, body, digest, ref, memoryJobID(repoKey, ref, digest, memoryJobKindProjection)}
	}
	a, b := makeInput("alpha", "A"), makeInput("alpha", "B")
	peer, newPeer := makeInput("peer", "original peer"), makeInput("peer", "new peer")
	writeEpisodeFixtureManifest(t, dir, now, repoKey, []sessionFixture{
		{id: a.name, branch: "main", relPath: "sessions/alpha.jsonl"},
		{id: peer.name, branch: "main", relPath: "sessions/peer.jsonl"},
	})
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(in input) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sessions", in.name+".jsonl"), []byte(in.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(a)
	write(peer)
	job := func(in input) memoryJob {
		t.Helper()
		j, err := memoryJobByID(dir, in.jobID)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	requireProof := func(inputs ...input) {
		t.Helper()
		m, err := bmanifest.Load(dir)
		if err != nil || m == nil || m.Sources == nil || m.Sources.History == nil {
			t.Fatalf("no active history: %v", err)
		}
		state, current := loadProjectionState(dir, m.Sources.History)
		if !current || len(state.Sessions) != len(inputs) {
			t.Fatalf("unexpected active receipts: %+v, current=%t", state, current)
		}
		for _, in := range inputs {
			if r, ok := state.receiptFor(in.ref); !ok || r.InputDigest != in.digest {
				t.Fatalf("receipt for %s = %+v, want %s", in.name, r, in.digest)
			}
		}
	}
	runMemoryProjectionLaneTest(t, dir, now)
	requireProof(a, peer)

	write(b)
	commitWrite := historyProjectionWriteFile
	t.Cleanup(func() { historyProjectionWriteFile = commitWrite })
	historyProjectionWriteFile = func(string, string, []byte, os.FileMode) error { return os.ErrPermission }
	for attempt := 1; attempt < memoryJobMaxAttempts; attempt++ {
		stats := runMemoryProjectionLaneTest(t, dir, now)
		failed := job(b)
		if stats.JobsRetried != 1 || failed.State != memoryJobStateRetryable || failed.Attempt != attempt || !failed.AvailableAt.After(now) {
			t.Fatalf("B attempt %d: %+v, stats %+v", attempt, failed, stats)
		}
		now = failed.AvailableAt
	}
	func() {
		exit := new(int)
		defer func() {
			historyProjectionWriteFile = commitWrite
			if got := recover(); got != exit {
				t.Fatalf("final claim did not stop after manifest publication: %v", got)
			}
		}()
		historyProjectionWriteFile = func(dir, rel string, data []byte, mode os.FileMode) error {
			// The descriptive README is written only after the active manifest
			// has been atomically replaced. Stop before the job ledger is settled.
			if rel == exportReadmeFileName {
				panic(exit)
			}
			return commitWrite(dir, rel, data, mode)
		}
		runMemoryProjectionLaneTest(t, dir, now)
	}()
	if j := job(b); j.State != memoryJobStateRunning || j.OwnerToken == "" || j.Attempt != memoryJobMaxAttempts {
		t.Fatalf("abandoned final claim: %+v", j)
	}
	if req, err := loadMemoryCancellationRequest(dir, b.jobID); err != nil || req != nil {
		t.Fatalf("unexpected cancellation for the committed job: %+v, %v", req, err)
	}
	requireProof(b, peer)

	write(a)
	if evidence == "receipt for different input" {
		// A second writer has replaced the active generation. Its receipt is
		// authentic and names the same session, but proves A rather than B.
		if out, err := execute(t, NewRootCommand(opts), "refresh", "history"); err != nil {
			t.Fatalf("replace active proof: %v %s", err, out)
		}
		requireProof(a, peer)
	}
	write(newPeer)
	if evidence == "unchanged checkpoint" {
		requireProof(b, peer)
	} else {
		m, err := bmanifest.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		source := m.Sources.History
		receiptPath := filepath.Join(dir, filepath.FromSlash(source.ProjectionStatePath))
		raw, err := os.ReadFile(receiptPath)
		if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != source.ProjectionStateDigest {
			t.Fatalf("bad fixture: receipt did not match the committed generation: %v", err)
		}
		// The export refreshes checkpoint metadata while retaining the active
		// projection pointer. Ordinary reads must now report stale.
		m.Sources.Sessions.LatestCheckpointID = "aaaaaaaaaaaa"
		for i := range m.Sources.Sessions.Sessions {
			if m.Sources.Sessions.Sessions[i].SessionID == a.name {
				m.Sources.Sessions.Sessions[i].LatestCheckpoint = m.Sources.Sessions.LatestCheckpointID
			}
		}
		if err := writeBrainManifestAndReadme(dir, *m); err != nil {
			t.Fatal(err)
		}
		after, err := bmanifest.Load(dir)
		if err != nil || after == nil || after.Sources == nil || after.Sources.History == nil ||
			after.Sources.History.ProjectionStatePath != source.ProjectionStatePath || after.Sources.History.ProjectionStateDigest != source.ProjectionStateDigest {
			t.Fatalf("checkpoint refresh replaced the projection receipt: %v", err)
		}
		if brainSessionsFingerprint(dir) == source.SessionsFingerprint {
			t.Fatal("checkpoint advance did not change the session fingerprint")
		}
		if _, state, _ := loadProjectionStateChecked(dir, source); state != projectionStateStale {
			t.Fatalf("ordinary receipt read after checkpoint advance = %s, want stale", state)
		}
		if evidence == "receipt bytes changed" {
			// The document still decodes and names B with its exact input digest.
			// Whitespace alone invalidates the hash committed by the manifest.
			if err := os.WriteFile(receiptPath, append(raw, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		onDisk, err := os.ReadFile(receiptPath)
		matches := fmt.Sprintf("sha256:%x", sha256.Sum256(onDisk)) == source.ProjectionStateDigest
		if err != nil || matches != (evidence != "receipt bytes changed") {
			t.Fatalf("unexpected receipt authentication before restart: match=%t, err=%v", matches, err)
		}
	}
	restart := runMemoryProjectionLaneTest(t, dir, now.Add(time.Second))
	requireProof(a, newPeer)
	settledPeer := job(newPeer)
	if restart.JobsRecovered != 1 || settledPeer.State != memoryJobStateComplete || settledPeer.Attempt != 1 || settledPeer.FinishedAt == nil {
		t.Fatalf("recovery failed to make progress on the new peer: %+v, %+v", restart, settledPeer)
	}
	proved := evidence == "unchanged checkpoint" || evidence == "original receipt"
	if displaced := job(b); displaced.State != memoryJobStateSuperseded || displaced.Attempt != memoryJobMaxAttempts || (proved && displaced.Error != nil) {
		t.Errorf("unexpected displaced job with %s: %+v", evidence, displaced)
	}
	write(b)
	final := runMemoryProjectionLaneTest(t, dir, now.Add(2*time.Second))
	restored := job(b)
	if proved {
		if restored.State != memoryJobStateComplete || restored.Attempt != memoryJobMaxAttempts+1 {
			t.Fatalf("B's proved fifth attempt was treated as an exhausted failure: %+v", restored)
		}
		requireProof(b, newPeer)
	} else {
		if restored.State != memoryJobStateRetryable || restored.Attempt != memoryJobMaxAttempts || final.JobsCompleted != 0 {
			t.Fatalf("%s authorized an unproved extra claim: %+v, %+v", evidence, restored, final)
		}
		requireProof(a, newPeer)
		if evidence == "receipt for different input" {
			digest, err := sessionTranscriptDigest(dir, "sessions/alpha.jsonl")
			if err != nil || digest != restored.InputDigest || restored.JobID != b.jobID {
				t.Fatalf("parked job does not match the canonical input: %+v, digest=%s %v", restored, digest, err)
			}
			now = now.Add(3 * time.Second)
			writes := 0
			historyProjectionWriteFile = func(d, path string, data []byte, mode os.FileMode) error {
				err := commitWrite(d, path, data, mode)
				if err == nil && d == dir && path == bmanifest.FileName {
					writes++
				}
				return err
			}
			out, stderr, err := executeSplit(t, NewRootCommand(opts), "memory", "retry", restored.JobID, "--json")
			var retry struct {
				Matched  int `json:"jobs_matched"`
				Eligible int `json:"jobs_eligible"`
			}
			if err != nil || json.Unmarshal([]byte(out), &retry) != nil || retry.Matched != 1 || retry.Eligible != 1 ||
				job(b).State != memoryJobStatePending || job(b).Attempt != restored.Attempt || writes != 0 {
				t.Fatalf("retry did not release the original parked job: %s %s %v writes=%d", out, stderr, err, writes)
			}
			// The exported fixture supplies this pass's canonical input.
			prepass, launch := memoryWorkerPrepass, memoryWorkerLaunchAfter
			memoryWorkerPrepass = func(context.Context, Options, string) error { return nil }
			memoryWorkerLaunchAfter = func(string, time.Duration, int) error { return nil }
			t.Cleanup(func() { memoryWorkerPrepass, memoryWorkerLaunchAfter = prepass, launch })
			out, stderr, err = executeSplit(t, NewRootCommand(opts), "memory", "worker", "--once")
			var stats memoryWorkerStats
			recovered := job(b)
			if err != nil || json.Unmarshal([]byte(out), &stats) != nil || stats.Paused || stats.AlreadyActive || stats.PrepassFailed ||
				stats.JobsCompleted != 1 || stats.JobsRetried != 0 || writes != 1 || recovered.JobID != restored.JobID || recovered.State != memoryJobStateComplete || recovered.Attempt != restored.Attempt+1 {
				t.Fatalf("authorized worker failed to recover original job: %+v, %s %s %v writes=%d", recovered, out, stderr, err, writes)
			}
			requireProof(b, newPeer)
		}
	}
	if j := job(newPeer); j.Attempt != settledPeer.Attempt || j.FinishedAt == nil || !j.FinishedAt.Equal(*settledPeer.FinishedAt) {
		t.Fatalf("restoring B repeated the peer's completed work: %+v -> %+v", settledPeer, j)
	}
}
