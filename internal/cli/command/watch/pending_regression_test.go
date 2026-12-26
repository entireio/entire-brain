package watch

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestLegacyWatchArgAndPendingCursorDoNotEnableDistillation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch.json")
	if err := os.WriteFile(path, []byte(`{"pending_distill":true,"last_fingerprint":"old"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, fp := range []string{"old", "new", "new"} {
		w := DefaultFlags()
		cmd := &cobra.Command{}
		BindFlags(cmd, &w)
		if err := cmd.ParseFlags([]string{"--distill", "--jobs", "3", "--agent", "codex", "--max-sessions", "10"}); err != nil {
			t.Fatal(err)
		}
		calls := 0
		Tick(context.Background(), io.Discard, w, path, Steps{Now: time.Now, Fingerprint: func(context.Context) string { return fp }, Refresh: func(context.Context) error { return nil }}, &calls)
		if calls != 0 || !LoadCursor(path).LastAgentSpendAt.IsZero() {
			t.Fatal("spent tokens on legacy settings")
		}
	}
}

func TestWatchDeferredSeedRetriesWithoutCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watch.json")
	now := time.Now().UTC()
	if err := SaveCursor(path, Cursor{LastFingerprint: "old", LastAgentSpendAt: now}); err != nil {
		t.Fatal(err)
	}
	w := DefaultFlags()
	w.SeedAgent = "codex"
	calls, seeds := 0, 0
	steps := Steps{Now: func() time.Time { return now }, Fingerprint: func(context.Context) string { return "new" }, Refresh: func(context.Context) error { return nil }, Seed: func(context.Context) error { seeds++; return nil }}
	for _, want := range []int{0, 1, 1} {
		Tick(context.Background(), io.Discard, w, path, steps, &calls)
		if seeds != want {
			t.Fatalf("got %d seeds, want %d", seeds, want)
		}
		now = now.Add(48 * time.Hour)
	}
}
