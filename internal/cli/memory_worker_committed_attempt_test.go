package cli

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestWorkerRecoversCommittedFinalAttemptWithoutCancellation(t *testing.T) {
	const repoKey = "github.com/acme/worker"
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	type input struct{ name, body, digest, ref, jobID string }
	makeInput := func(name, text string) input {
		body := fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":%q}}\n", text)
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))
		ref, _ := conversationSessionRef(repoKey, "main", name, digest)
		return input{name, body, digest, ref, memoryJobID(repoKey, ref, digest, memoryJobKindProjection)}
	}
	a, b := makeInput("alpha", "A"), makeInput("alpha", "B")
	peer, newPeer := makeInput("peer", "original peer"), makeInput("peer", "new peer")
	dir := writeEpisodeFixture(t, now, repoKey, []sessionFixture{
		{id: a.name, branch: "main", relPath: "sessions/alpha.jsonl", transcript: a.body},
		{id: peer.name, branch: "main", relPath: "sessions/peer.jsonl", transcript: peer.body},
	})
	write := func(in input) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sessions", in.name+".jsonl"), []byte(in.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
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

	// Both paths stay put, so B's committed receipt is still authenticated
	// when the next coordinator takes over. Its work now includes A and a peer.
	write(a)
	write(newPeer)
	requireProof(b, peer)
	restart := runMemoryProjectionLaneTest(t, dir, now.Add(time.Second))
	requireProof(a, newPeer)
	settledPeer := job(newPeer)
	if restart.JobsRecovered != 1 || settledPeer.State != memoryJobStateComplete || settledPeer.Attempt != 1 || settledPeer.FinishedAt == nil {
		t.Fatalf("recovery failed to make progress on the new peer: %+v, %+v", restart, settledPeer)
	}
	if displaced := job(b); displaced.State != memoryJobStateSuperseded || displaced.Attempt != memoryJobMaxAttempts || displaced.Error != nil {
		t.Errorf("the committed B job retained a failure after A returned: %+v", displaced)
	}
	write(b)
	runMemoryProjectionLaneTest(t, dir, now.Add(2*time.Second))
	if restored := job(b); restored.State != memoryJobStateComplete || restored.Attempt != memoryJobMaxAttempts+1 {
		t.Fatalf("B's proved fifth attempt was treated as an exhausted failure: %+v", restored)
	}
	requireProof(b, newPeer)
	if j := job(newPeer); j.Attempt != settledPeer.Attempt || j.FinishedAt == nil || !j.FinishedAt.Equal(*settledPeer.FinishedAt) {
		t.Fatalf("restoring B repeated the peer's completed work: %+v -> %+v", settledPeer, j)
	}
}
