package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

func factIndexRuntimeFixture(t *testing.T) (Options, string) {
	t.Helper()
	opts, brainDir := retrievalSurfaceFixture(t)
	padFactIndexRuntimeStore(t, brainDir, "feature", 128)
	return opts, brainDir
}

func padFactIndexRuntimeStore(t *testing.T, brainDir, branch string, count int) {
	t.Helper()
	records, err := factstore.Load(brainDir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		records = append(records, factRecord{ID: fmt.Sprintf("fact:index-fixture-%d", len(records)), Text: fmt.Sprintf("Independent retained fixture %d. ", i) + strings.Repeat("Unrelated configuration preserves independent fixture material. ", 12), Paths: []string{"project.fixture.index"}, Branch: branch, Status: factStatusActive, UpdatedAt: time.Unix(1, 0).UTC()})
	}
	if err = factstore.Write(brainDir, records); err != nil {
		t.Fatal(err)
	}
}

// These tests exercise the command wiring as well as the scorer. A warm cache
// must never bypass canonical reads or become a second source of fact payloads.

func assertFactIndexRuntimeSurface(t *testing.T, surface string) {
	t.Helper()
	opts, brainDir := factIndexRuntimeFixture(t)
	run := func() (string, error) {
		t.Helper()
		root := NewRootCommand(opts)
		args := []string{surface, "orion", "--json"}
		if surface == "query" || surface == "search" {
			args = append(args, "--source", "fact")
		}
		if surface == "brief" {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			err := runBrainBrief(context.Background(), cmd, opts, brainBriefOptions{limit: 10, json: true}, "orion")
			return out.String(), err
		}
		return execute(t, root, args...)
	}
	for range 2 {
		out, err := run()
		if err != nil || !strings.Contains(out, "orion local retrieval fact") || !strings.Contains(out, "global convention applies everywhere") {
			t.Fatalf("%s retrieval: %v\n%s", surface, err, out)
		}
	}
	directory, err := factIndexDirectory(opts.Env, brainDir)
	if err != nil {
		t.Fatal(err)
	}
	markers, err := filepath.Glob(filepath.Join(directory, "*.lex"))
	if err != nil || len(markers) != 1 {
		t.Fatalf("runtime did not reuse a committed index: %v, %v", markers, err)
	}
	local, err := factstore.Load(brainDir)
	if err != nil {
		t.Fatal(err)
	}
	local[0].Text = "orion canonical replacement"
	if err = factstore.Write(brainDir, local); err != nil {
		t.Fatal(err)
	}
	out, err := run()
	if err != nil || !strings.Contains(out, "orion canonical replacement") || strings.Contains(out, "orion local retrieval fact") {
		t.Fatalf("warm cache hid canonical update: %v\n%s", err, out)
	}
	for _, invalid := range []string{"{broken canonical", `{"schema_version":999,"records":{}}`} {
		if err = os.WriteFile(filepath.Join(brainDir, "facts", "store.json"), []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		out, err = run()
		if surface == "brief" {
			// Brief retains its existing degraded report for unavailable memories.
			if !strings.Contains(out, "memories unavailable") || strings.Contains(out, "orion canonical replacement") {
				t.Fatalf("warm brief hid canonical corruption/schema error: %v\n%s", err, out)
			}
		} else if err == nil {
			t.Fatalf("warm cache hid canonical corruption/schema error: %s", out)
		}
	}

}
func TestFactIndexRuntimeRecall(t *testing.T) {
	t.Parallel()
	assertFactIndexRuntimeSurface(t, "recall")
}
func TestFactIndexRuntimeLegacyAndGlobalChanges(t *testing.T) {
	t.Parallel()
	opts, brainDir := factIndexRuntimeFixture(t)
	run := func() string {
		t.Helper()
		out, err := execute(t, NewRootCommand(opts), "recall", "orion", "--json")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	_ = run()
	legacy := factRecord{ID: "fact:000000000000000000000042", Text: "orion late legacy observation", Paths: []string{"legacy.note"}, Branch: "feature", Status: factStatusActive, UpdatedAt: opts.Now()}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(brainDir, "facts", "feature-legacy", "facts.ndjson")
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	rememberGlobal(t, opts, "orion late global preference")
	out := run()
	if !strings.Contains(out, legacy.Text) || !strings.Contains(out, "orion late global preference") {
		t.Fatalf("warm cache hid legacy or global changes: %s", out)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if out = run(); strings.Contains(out, legacy.Text) {
		t.Fatalf("deleted legacy fact survived in cache: %s", out)
	}
}

func TestFactIndexRuntimeBypassesUnprofitablePreparation(t *testing.T) {
	t.Parallel()
	for _, filtered := range []bool{false, true} {
		t.Run(fmt.Sprint("filtered=", filtered), func(t *testing.T) {
			t.Parallel()
			opts, brainDir := retrievalSurfaceFixture(t)
			query := "orion"
			if filtered {
				padFactIndexRuntimeStore(t, brainDir, "feature", 128)
				padFactIndexRuntimeStore(t, brainDir, "other", 128)
				query = "independent"
			}
			source, err := factstore.Load(brainDir)
			if err != nil {
				t.Fatal(err)
			}
			selected := source
			if filtered {
				selected = nil
				for _, record := range source {
					if record.Branch == "feature" {
						selected = append(selected, record)
					}
				}
			}
			want := rankFacts(selected, query, 10, false)
			got, err := rankFactsInStore(context.Background(), opts.Env, factstore.CaptureRepositorySnapshot(brainDir), source, selected, query, 10, false)
			a, _ := json.Marshal(want)
			b, _ := json.Marshal(got)
			if err != nil || !bytes.Equal(a, b) {
				t.Fatalf("adaptive scan changed results: %v\n%s\n%s", err, a, b)
			}
			if _, err = os.Stat(filepath.Join(opts.Env.PluginCacheDir, factIndexNamespace)); !os.IsNotExist(err) {
				t.Fatalf("unprofitable preparation performed cache I/O: %v", err)
			}
		})
	}
}
