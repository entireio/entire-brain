package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

// Exercise checkpoint metadata decoding, branch selection and the on-disk
// manifest, not a distill-only view of the offsets.
func checkpointRow(t *testing.T, dir, id, previous, branch, body string, raw, compact int, at time.Time) exportSession {
	t.Helper()
	data := fmt.Sprintf(`{"session_id":"s1","checkpoint_id":%q,"previous_checkpoint_id":%q,"branch":%q,"checkpoint_transcript_start":%d,"compact_transcript_start":%d,"created_at":%q}`, id, previous, branch, raw, compact, at.Format(time.RFC3339))
	var meta checkpointExportSession
	if err := json.Unmarshal([]byte(data), &meta); err != nil {
		t.Fatal(err)
	}
	selected := map[string]selectedSession{}
	addSnapshotSession(selected, id, 0, "full.jsonl", "transcript.jsonl", meta, "", checkpointBranchDestinations{})
	row := flattenSessions(selected)[0]
	row.TranscriptPath = "sessions/" + id + "/s1.jsonl"
	p := filepath.Join(dir, row.TranscriptPath)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return row
}

func publishCheckpointRows(t *testing.T, dir, mode string, rows ...exportSession) {
	t.Helper()
	now := rows[len(rows)-1].CreatedAt
	manifest := exportManifest{
		SchemaVersion: bmanifest.SchemaVersion, GeneratedAt: now, DefaultBranch: "main",
		Sources: &brainSources{Sessions: &sessionSourceManifest{
			GeneratedAt: now, DefaultBranch: "main", TranscriptMode: mode, Sessions: rows,
		}},
	}
	if err := writeBrainManifestAndReadme(dir, manifest); err != nil {
		t.Fatal(err)
	}
}

func TestDistillCheckpointMarathon(t *testing.T) {
	// COR-2502. A branchless row and a branch row resolve to main. Each
	// checkpoint rewrites compact history and changes the branch row's key.
	now := time.Unix(1730000000, 0).UTC()
	repo, dir := t.TempDir(), t.TempDir()
	old := checkpointRow(t, dir, "cp0", "", "", "original peer cell returns 404\n", 0, 0, now)
	var inputs []string
	var mu sync.Mutex
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, concurrency: 3, timeout: time.Minute,
		run: func(_ context.Context, _ string, _ []string, input []byte, _ time.Duration) (string, error) {
			if strings.HasPrefix(string(input), "CANDIDATES") {
				return "", nil
			}
			mu.Lock()
			defer mu.Unlock()
			inputs = append(inputs, string(input))
			if strings.Contains(string(input), "404") {
				return fmt.Sprintf("project.testing.cells\tA peer cell returns 404 for a missing run (wording %d).\n", len(inputs)), nil
			}
			return "", nil
		}}
	for i := 1; i <= 5; i++ {
		at := now.Add(time.Duration(i) * 8 * time.Hour)
		body := fmt.Sprintf("rewritten %d peer cell returns 404\n", i)
		for n := 1; n <= min(i, 4); n++ {
			body += fmt.Sprintf("observation %d\n", n)
		}
		current := checkpointRow(t, dir, fmt.Sprintf("cp%d", i), fmt.Sprintf("cp%d", i-1), "main", body, 99, i, at)
		publishCheckpointRows(t, dir, "compact", old, current)
		if _, err := runDistillForBrain(context.Background(), repo, dir, opts, at); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"1\toriginal peer cell returns 404\n", "2\tobservation 1\n", "3\tobservation 2\n", "4\tobservation 3\n", "5\tobservation 4\n"}
	slices.Sort(inputs)
	if !slices.Equal(inputs, want) {
		t.Errorf("agent inputs = %q, want %q", inputs, want)
	}
	facts, err := factstore.Load(dir)
	if err != nil || len(facts) != 1 || facts[0].Status != factStatusActive {
		t.Fatalf("want exactly one active 404 fact, got %d records, err=%v", len(facts), err)
	}
}

func TestDistillCheckpointRange(t *testing.T) {
	for _, tc := range []struct {
		name, mode, prev, body, want string
		raw, compact                 int
	}{
		{"raw offset", "raw", "a", "changed\nnew\n", "2\tnew\n", 1, 3},
		{"compact offset", "compact", "a", "rewritten\nsummary\nnew\n", "3\tnew\n", 1, 2},
		{"skipped checkpoint", "compact", "b", "old\nmissed\nnew\n", "2\tmissed\n3\tnew\n", 1, 2},
		{"overlapping turn", "compact", "a", "old\nnew\n", "2\tnew\n", 0, 0},
		{"invalid offset", "raw", "a", "unrelated\nnew\n", "1\tunrelated\n2\tnew\n", 99, 0},
		{"no growth", "compact", "a", "old\n", "", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1730000000, 0).UTC()
			repo := t.TempDir()
			dir, inputs, opts := chunkCacheFixture(t, now, "old\n")
			opts.maxChunkBytes = 1024
			publishCheckpointRows(t, dir, tc.mode, checkpointRow(t, dir, "a", "", "main", "old\n", 9, 9, now))
			if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now); err != nil {
				t.Fatal(err)
			}
			if got := chunkCallsOnly(*inputs); len(got) != 1 || got[0] != "1\told\n" {
				t.Fatalf("first pass %q", got)
			}
			*inputs = nil
			publishCheckpointRows(t, dir, tc.mode, checkpointRow(t, dir, "c", tc.prev, "main", tc.body, tc.raw, tc.compact, now.Add(time.Hour)))
			if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(chunkCallsOnly(*inputs), ""); got != tc.want {
				t.Fatalf("agent input = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDistillCheckpointNewestFirst(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	dir, inputs, opts := chunkCacheFixture(t, now, "unused")
	opts.newestFirst = true
	opts.maxSessions = 1
	older := checkpointRow(t, dir, "a", "", "", "old\n", 0, 0, now)
	latest := checkpointRow(t, dir, "b", "a", "main", "old\nnew\n", 1, 1, now.Add(time.Hour))
	publishCheckpointRows(t, dir, "compact", older, latest)
	for i := 0; i < 3; i++ {
		if _, err := runDistillForBrain(context.Background(), t.TempDir(), dir, opts, now); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(chunkCallsOnly(*inputs), ""); got != "1\told\n2\tnew\n" {
		t.Fatalf("repeated work with a capped watcher: %q", got)
	}
}

func TestDistillCheckpointRetry(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	repo := t.TempDir()
	dir, inputs, opts := chunkCacheFixture(t, now, "unused")
	publishCheckpointRows(t, dir, "compact", checkpointRow(t, dir, "a", "", "main", "old\n", 0, 0, now))
	if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now); err != nil {
		t.Fatal(err)
	}
	publishCheckpointRows(t, dir, "compact", checkpointRow(t, dir, "b", "a", "main", "rewritten\nnew\n", 0, 1, now.Add(time.Hour)))
	failed := opts
	failed.run = func(context.Context, string, []string, []byte, time.Duration) (string, error) {
		return "", fmt.Errorf("offline")
	}
	if _, err := runDistillForBrain(context.Background(), repo, dir, failed, now); err == nil {
		t.Fatal("missing extraction failure")
	}
	*inputs = nil
	if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now); err != nil {
		t.Fatal(err)
	}
	if got := chunkCallsOnly(*inputs); !slices.Equal(got, []string{"2\tnew\n"}) {
		t.Fatalf("retry = %q", got)
	}
}

func TestDistillCheckpointFileless(t *testing.T) {
	// Use a real Git-backed export and the previous release's fingerprint-only
	// cache. The first checkpoint after an upgrade must not replay history.
	env, dir, repo := filelessCheckpointFixtureWithTranscript(t, "old\n")
	runFilelessExport(t, env, "", false)
	_, inputs, opts := chunkCacheFixture(t, env.Now(), "unused")
	if _, err := runDistillForBrain(context.Background(), repo, dir, opts, env.Now()); err != nil {
		t.Fatal(err)
	}
	cache := loadDistillCache(dir)
	cache.Checkpoints = nil
	if err := saveDistillCache(dir, cache); err != nil {
		t.Fatal(err)
	}
	*inputs = nil
	root := checkpointPath("bbb222bbb222")
	for rel, body := range map[string]string{
		"/metadata.json":   `{"branch":"main","sessions":[{"metadata":"/` + root + `/0/metadata.json","transcript":"/` + root + `/0/full.jsonl"}]}`,
		"/0/metadata.json": `{"checkpoint_id":"bbb222bbb222","previous_checkpoint_id":"aaa111aaa111","checkpoint_transcript_start":1,"compact_transcript_start":2,"session_id":"session-one","branch":"main","created_at":"2026-01-02T00:00:00Z"}`,
		"/0/full.jsonl":    "old\nnew\n",
	} {
		path := filepath.Join(repo, root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	liveGit(t, repo, "add", ".")
	liveGit(t, repo, "commit", "-qm", "next checkpoint")
	liveGit(t, repo, "update-ref", v1MainRef, "HEAD")
	runFilelessExport(t, env, "", false)
	if _, err := runDistillForBrain(context.Background(), repo, dir, opts, env.Now()); err != nil {
		t.Fatal(err)
	}
	if got := chunkCallsOnly(*inputs); !slices.Equal(got, []string{"2\tnew\n"}) {
		t.Fatalf("after upgrade: %q", got)
	}
}

// Older exports have neither boundary field. A matching prefix must still
// survive a branch move, partial last chunk and a checkpoint with no growth.
// A correction in the new text must reach the extractor even if the wording
// is almost identical to the previous fact.
func TestDistillCheckpointLegacyGrowth(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	repo := t.TempDir()
	dir, inputs, opts := chunkCacheFixture(t, now, "unused")
	opts.maxChunkBytes = 1024
	const first = "A peer cell returns 404 for a missing run.\n"
	const correction = "A peer cell returns 403 for a missing run.\n"
	for i, body := range []string{first, first + correction, first + correction} {
		branch := "topic"
		if i > 0 {
			branch = "main"
		}
		at := now.Add(time.Duration(i) * time.Hour)
		row := checkpointRow(t, dir, fmt.Sprint(i), "", branch, body, 0, 0, at)
		publishCheckpointRows(t, dir, "raw", row)
		if _, err := runDistillForBrain(context.Background(), repo, dir, opts, at); err != nil {
			t.Fatal(err)
		}
	}
	if got := chunkCallsOnly(*inputs); !slices.Equal(got, []string{"1\t" + first, "2\t" + correction}) {
		t.Fatalf("agent inputs = %q", got)
	}
}

func TestDistillCheckpointPlanMatchesRun(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	repo := t.TempDir()
	dir, inputs, opts := chunkCacheFixture(t, now, "unused")
	opts.maxChunkBytes = 8
	publishCheckpointRows(t, dir, "raw", checkpointRow(t, dir, "a", "", "main", "alpha\nbeta\n", 0, 0, now))
	if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now); err != nil {
		t.Fatal(err)
	}
	*inputs = nil
	publishCheckpointRows(t, dir, "raw", checkpointRow(t, dir, "b", "a", "main", "old A\nold B\ngamma\n", 2, 0, now.Add(time.Hour)))
	manifest, err := bmanifest.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	salt := loadDistillCache(dir).Checkpoints["s1"].Salt
	plan, err := buildDistillPlan(dir, manifest, opts, salt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := chunkCallsOnly(*inputs); plan.Chunks != 1 || !slices.Equal(got, []string{"3\tgamma\n"}) {
		t.Fatalf("planned %d chunks, dispatched %q", plan.Chunks, got)
	}
}
