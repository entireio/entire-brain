package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// A grown transcript whose last chunk was PARTIAL re-dispatched that chunk
// whole, re-extracting its already-distilled lines at every checkpoint. The
// watermark cuts at the exact line, so only appended content reaches the agent.
func TestDistillWatermarkCutsGrownTranscriptMidChunk(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	// maxChunkBytes 30 fits two numbered lines per chunk: three lines chunk as
	// [1-2] and a partial [3].
	brainDir, inputs, opts := chunkCacheFixture(t, now, "alpha one\nalpha two\nalpha three\n")

	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now); err != nil {
		t.Fatalf("first distill: %v", err)
	}
	if calls := len(chunkCallsOnly(*inputs)); calls != 2 {
		t.Fatalf("fixture must chunk as [1-2],[3], got %d calls", calls)
	}
	rawLen := len(*inputs)

	growTranscript(t, brainDir, "alpha four\n")
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now.Add(time.Minute)); err != nil {
		t.Fatalf("second distill: %v", err)
	}
	second := chunkCallsOnly((*inputs)[rawLen:])
	if len(second) != 1 {
		t.Fatalf("growth past a partial chunk must dispatch exactly the new lines, got %d calls: %q", len(second), second)
	}
	if !strings.Contains(second[0], "4\talpha four") {
		t.Fatalf("tail must carry the appended line with its absolute number, got %q", second[0])
	}
	if strings.Contains(second[0], "alpha three") {
		t.Fatalf("already-distilled line re-dispatched: %q", second[0])
	}
}

// writeDuplicateRowFixture lays down the field shape behind COR-2502: one
// session exported twice on the default branch — a branchless row at an older
// checkpoint and a branch row at a newer one — which gives the copies
// checkpoint-discriminated cache keys.
func writeDuplicateRowFixture(t *testing.T, now time.Time, brainDir, mainCheckpoint string) {
	t.Helper()
	manifest := exportManifest{
		SchemaVersion: bmanifest.SchemaVersion,
		GeneratedAt:   now,
		DefaultBranch: "main",
		Sources: &brainSources{Sessions: &sessionSourceManifest{GeneratedAt: now, DefaultBranch: "main", Sessions: []exportSession{
			{SessionID: "s1", LatestCheckpoint: "cpA", TranscriptPath: "sessions/unknown/s1.jsonl", CreatedAt: now.Add(-2 * time.Hour)},
			{SessionID: "s1", Branch: "main", LatestCheckpoint: mainCheckpoint, TranscriptPath: "sessions/main/s1.jsonl", CreatedAt: now.Add(-time.Hour)},
		}}},
	}
	if err := writeBrainManifestAndReadme(brainDir, manifest); err != nil {
		t.Fatal(err)
	}
}

// A new checkpoint re-keys a duplicated session's cache entries, which used to
// orphan the chunk record and re-extract the WHOLE transcript every checkpoint
// (COR-2502's marathon). The watermark is keyed by session alone, so only the
// new lines dispatch.
func TestDistillWatermarkSurvivesCheckpointRekeyedDuplicateRows(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	brainDir := t.TempDir()
	for path, content := range map[string]string{
		"sessions/unknown/s1.jsonl": "alpha one\nalpha two\n",
		"sessions/main/s1.jsonl":    "alpha one\nalpha two\nalpha three\n",
	} {
		p := filepath.Join(brainDir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeDuplicateRowFixture(t, now, brainDir, "cpB")

	var inputs []string
	fakeRun := func(_ context.Context, _ string, _ []string, input []byte, _ time.Duration) (string, error) {
		inputs = append(inputs, string(input))
		return fmt.Sprintf("project.testing.chunks\tFact number %d about chunk input.\n", len(inputs)), nil
	}
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, run: fakeRun, maxChunkBytes: 30, timeout: time.Minute, concurrency: 1}

	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now); err != nil {
		t.Fatalf("first distill: %v", err)
	}
	rawLen := len(inputs)

	// The session advances: new content, new checkpoint on the branch row.
	growTranscript(t, brainDir, "alpha four\n")
	writeDuplicateRowFixture(t, now.Add(time.Minute), brainDir, "cpC")
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now.Add(time.Minute)); err != nil {
		t.Fatalf("second distill: %v", err)
	}
	second := chunkCallsOnly(inputs[rawLen:])
	if len(second) != 1 {
		t.Fatalf("a re-keyed duplicate session must dispatch only its new lines, got %d calls: %q", len(second), second)
	}
	if !strings.Contains(second[0], "4\talpha four") || strings.Contains(second[0], "alpha three") {
		t.Fatalf("tail must carry only the appended line, got %q", second[0])
	}
}

// Rewritten history (a re-rendered compact transcript) invalidates the
// watermark's prefix hash, so extraction falls back to the full transcript
// instead of silently skipping content it never saw.
func TestDistillWatermarkFallsBackWhenPrefixRewritten(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	brainDir, inputs, opts := chunkCacheFixture(t, now, "alpha one\nalpha two\nalpha three\n")

	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now); err != nil {
		t.Fatalf("first distill: %v", err)
	}
	rawLen := len(*inputs)

	p := filepath.Join(brainDir, "sessions", "main", "s1.jsonl")
	if err := os.WriteFile(p, []byte("ALPHA REWRITTEN\nalpha two\nalpha three\nalpha four\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now.Add(time.Minute)); err != nil {
		t.Fatalf("second distill: %v", err)
	}
	second := chunkCallsOnly((*inputs)[rawLen:])
	joined := strings.Join(second, "\n---\n")
	if !strings.Contains(joined, "1\tALPHA REWRITTEN") {
		t.Fatalf("a rewritten prefix must be re-extracted, got %q", joined)
	}
}

// A failed tail call must not lose the watermark: the retry run re-dispatches
// the tail only, not the whole transcript (the session's fingerprint and chunk
// record are dropped on failure, so the watermark is the only memory left).
func TestDistillWatermarkSurvivesFailedTailRetry(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	failSix := true
	var inputs []string
	fakeRun := func(_ context.Context, _ string, _ []string, input []byte, _ time.Duration) (string, error) {
		inputs = append(inputs, string(input))
		if failSix && strings.Contains(string(input), "6\talpha six") {
			return "", fmt.Errorf("transient agent failure")
		}
		return fmt.Sprintf("project.testing.chunks\tFact number %d about chunk input.\n", len(inputs)), nil
	}
	brainDir := writeSingleSessionFixture(t, now, "alpha one\nalpha two\nalpha three\n")
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, run: fakeRun, maxChunkBytes: 30, timeout: time.Minute, concurrency: 1}

	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now); err != nil {
		t.Fatalf("first distill: %v", err)
	}

	growTranscript(t, brainDir, "alpha four\nalpha five\nalpha six\n")
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now.Add(time.Minute)); err != nil {
		t.Fatalf("second distill must survive a partial failure: %v", err)
	}

	failSix = false
	rawLen := len(inputs)
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("third distill: %v", err)
	}
	third := chunkCallsOnly(inputs[rawLen:])
	joined := strings.Join(third, "\n---\n")
	if strings.Contains(joined, "1\talpha one") {
		t.Fatalf("retry must not re-extract content before the watermark, got %q", joined)
	}
	if !strings.Contains(joined, "6\talpha six") {
		t.Fatalf("retry must re-dispatch the failed tail, got %q", joined)
	}
}

// COR-2502's marathon, at the extraction layer: a 33-hour session exported as
// duplicate rows advanced through 4 checkpoints, and every advance re-keyed the
// cache entries and re-extracted the WHOLE transcript (~170 facts per
// checkpoint). Replay the sequence: each checkpoint must dispatch exactly its
// new line, and a checkpoint with no new content must dispatch nothing.
func TestDistillWatermarkStopsMarathonReextraction(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	brainDir := t.TempDir()
	for path, content := range map[string]string{
		"sessions/unknown/s1.jsonl": "alpha one\nalpha two\n",
		"sessions/main/s1.jsonl":    "alpha one\nalpha two\nalpha three\n",
	} {
		p := filepath.Join(brainDir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeDuplicateRowFixture(t, now, brainDir, "cp1")

	var inputs []string
	fakeRun := func(_ context.Context, _ string, _ []string, input []byte, _ time.Duration) (string, error) {
		inputs = append(inputs, string(input))
		return fmt.Sprintf("project.testing.chunks\tFact number %d about chunk input.\n", len(inputs)), nil
	}
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, run: fakeRun, maxChunkBytes: 30, timeout: time.Minute, concurrency: 1}

	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now); err != nil {
		t.Fatalf("initial distill: %v", err)
	}

	growth := []string{"alpha four\n", "alpha five\n", "alpha six\n"}
	for tick, addition := range growth {
		at := now.Add(time.Duration(tick+1) * time.Hour)
		growTranscript(t, brainDir, addition)
		writeDuplicateRowFixture(t, at, brainDir, fmt.Sprintf("cp%d", tick+2))
		rawLen := len(inputs)
		if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, at); err != nil {
			t.Fatalf("checkpoint %d distill: %v", tick+2, err)
		}
		calls := chunkCallsOnly(inputs[rawLen:])
		if len(calls) != 1 {
			t.Fatalf("checkpoint %d must dispatch exactly its new line, got %d calls: %q", tick+2, len(calls), calls)
		}
		wantLine := fmt.Sprintf("%d\t%s", tick+4, strings.TrimSuffix(addition, "\n"))
		if !strings.Contains(calls[0], wantLine) || strings.Contains(calls[0], "alpha three") {
			t.Fatalf("checkpoint %d must extract only %q, got %q", tick+2, wantLine, calls[0])
		}
	}

	// A checkpoint that adds no content (a commit without new conversation)
	// must cost nothing.
	writeDuplicateRowFixture(t, now.Add(5*time.Hour), brainDir, "cp9")
	rawLen := len(inputs)
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), brainDir, opts, now.Add(5*time.Hour)); err != nil {
		t.Fatalf("no-growth checkpoint distill: %v", err)
	}
	if calls := chunkCallsOnly(inputs[rawLen:]); len(calls) != 0 {
		t.Fatalf("a no-growth checkpoint must dispatch nothing, got %q", calls)
	}
}
