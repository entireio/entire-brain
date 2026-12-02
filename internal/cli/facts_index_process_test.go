package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/cmd/entire/cli/execx"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// This opt-in proof builds two real CLI binaries. The second panics if document
// tokenization runs: a successful warm query must therefore use persisted data.
func TestFactIndexReuseAcrossCLIProcesses(t *testing.T) {
	t.Parallel()
	if os.Getenv("ENTIRE_FACT_INDEX_REUSE_PROOF") != "1" {
		t.Skip("set ENTIRE_FACT_INDEX_REUSE_PROOF=1 to build the two CLI binaries")
	}
	root := t.TempDir()
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(repo, "internal", "cli", "facts_bm25.go")
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	signature := "func factSearchTokens(f factRecord) []string {"
	if bytes.Count(raw, []byte(signature)) != 1 {
		t.Fatal("document tokenizer moved; update poison overlay")
	}
	poisoned := bytes.Replace(raw, []byte(signature), []byte(signature+"\n panic(\"ENH004_DOCUMENT_TOKENIZATION\")\n"), 1)
	poisonSource := filepath.Join(root, "poison.go")
	if err = os.WriteFile(poisonSource, poisoned, 0600); err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(root, "overlay.json")
	factProcessWriteJSON(t, overlay, map[string]any{"Replace": map[string]string{source: poisonSource}})
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	normal, poison := filepath.Join(root, "brain"+suffix), filepath.Join(root, "brain-poison"+suffix)
	for _, item := range []struct {
		path    string
		overlay bool
	}{{normal, false}, {poison, true}} {
		args := []string{"build", "-o", item.path}
		if item.overlay {
			args = append(args, "-overlay", overlay)
		}
		args = append(args, "./cmd/entire-brain")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		cmd := execx.NonInteractive(ctx, goBin, args...)
		cmd.Dir = repo
		output, buildErr := cmd.CombinedOutput()
		cancel()
		if buildErr != nil {
			t.Fatalf("build: %v\n%s", buildErr, output)
		}
	}
	records := factProcessSynthetic(512)
	records[0].Text += " reuseanchor"
	runner := factProcessRunner{t: t, config: factProcessConfig{OutputDir: filepath.Join(root, "fixture"), Binaries: []factProcessBinary{{Label: "normal", Path: normal, Revision: "working-tree"}}}}
	fixture := runner.fixture("reuse", records, []string{"reuseanchor"})
	fixtureRoot := fixture.Roots[0]
	run := func(binary string, wantPoison bool) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := execx.NonInteractive(ctx, binary, "workspace", "query", "enh004-benchmark", "reuseanchor", "--source", "fact", "--json")
		cmd.Dir = filepath.Join(fixtureRoot, "cwd")
		cmd.Env = factProcessEnvironment(fixtureRoot)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		if wantPoison {
			if runErr == nil || !strings.Contains(stderr.String(), "ENH004_DOCUMENT_TOKENIZATION") {
				t.Fatalf("expected tokenizer poison: %v\n%s\n%s", runErr, &stdout, &stderr)
			}
		} else {
			if runErr != nil {
				t.Fatalf("CLI: %v\n%s", runErr, &stderr)
			}
			var envelope struct {
				Results []struct {
					Error string `json:"error"`
				} `json:"results"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || len(envelope.Results) != 1 || envelope.Results[0].Error != "" {
				t.Fatalf("workspace failure: %s", &stdout)
			}
		}
		return stdout.Bytes()
	}
	// The poison must trip cold, otherwise a successful warm run proves nothing.
	run(poison, true)
	// Start two independent CLI readers before waiting for either. An optional
	// cache lock loser must still return the same current canonical result.
	concurrent := make([]*exec.Cmd, 2)
	outputs := make([]bytes.Buffer, 2)
	errors := make([]bytes.Buffer, 2)
	for i := range concurrent {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := execx.NonInteractive(ctx, normal, "workspace", "query", "enh004-benchmark", "reuseanchor", "--source", "fact", "--json")
		cmd.Dir = filepath.Join(fixtureRoot, "cwd")
		cmd.Env = factProcessEnvironment(fixtureRoot)
		cmd.Stdout, cmd.Stderr = &outputs[i], &errors[i]
		concurrent[i] = cmd
		if err := cmd.Start(); err != nil {
			for _, started := range concurrent[:i] {
				_ = started.Process.Kill()
				_ = started.Wait()
			}
			t.Fatal(err)
		}
	}
	for i, cmd := range concurrent {
		if err := cmd.Wait(); err != nil {
			t.Errorf("concurrent CLI %d: %v %s", i, err, &errors[i])
		}
	}
	if t.Failed() {
		return
	}
	if !bytes.Equal(outputs[0].Bytes(), outputs[1].Bytes()) {
		t.Fatal("concurrent CLI outputs differ")
	}
	first := run(normal, false)
	visible, err := factProcessContainsFactText(first, "reuseanchor")
	if err != nil || !visible {
		t.Fatal("fixture result absent")
	}
	before := runner.cacheInventory(fixtureRoot)
	warm := run(poison, false)
	if !bytes.Equal(first, warm) {
		t.Fatal("cross-process reuse changed output")
	}
	after := runner.cacheInventory(fixtureRoot)
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if len(before) == 0 || !bytes.Equal(a, b) {
		t.Fatal("warm process rewrote or did not reuse cache")
	}
	// Uniform kind changes preserve the lexical sequence even if a loader
	// orders records by kind. A new process must expose the current heading
	// while the poisoned tokenizer proves preparation is still reused.
	for i := range records {
		records[i].Kind = "gotcha"
	}
	if err = factstore.Write(fixture.BrainDirs[0], records); err != nil {
		t.Fatal(err)
	}
	current := run(normal, false)
	var metadata struct {
		Results []struct {
			Results []struct {
				Heading string `json:"heading"`
			} `json:"results"`
		} `json:"results"`
	}
	if err = json.Unmarshal(current, &metadata); err != nil || len(metadata.Results) != 1 || len(metadata.Results[0].Results) != 1 || metadata.Results[0].Results[0].Heading != "gotcha" {
		t.Fatalf("metadata-only write returned stale heading: %v %s", err, current)
	}
	if got := run(poison, false); !bytes.Equal(current, got) {
		t.Fatal("metadata-only write changed poisoned output")
	}
	after = runner.cacheInventory(fixtureRoot)
	b, _ = json.Marshal(after)
	if !bytes.Equal(a, b) {
		t.Fatal("unchanged lexical sequence rebuilt preparation")
	}
	// Retraction must be visible through actual CLI processes. Record ordering
	// may change, so first let the normal process refresh any required generation.
	records[0].Status = factStatusRetracted
	if err = factstore.Write(fixture.BrainDirs[0], records); err != nil {
		t.Fatal(err)
	}
	current = run(normal, false)
	visible, err = factProcessContainsFactText(current, "reuseanchor")
	if err != nil || visible {
		t.Fatal("retracted payload returned")
	}
	if got := run(poison, false); !bytes.Equal(current, got) {
		t.Fatal("warm process returned stale retracted data")
	}
	// A lexical edit must invalidate reuse and reach document tokenization again.
	records[0].Text += " changedlexicalinput"
	if err = factstore.Write(fixture.BrainDirs[0], records); err != nil {
		t.Fatal(err)
	}
	run(poison, true)
	for _, binary := range []string{normal, poison} {
		hash, err := factProcessFileHash(binary)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s sha256=%s", filepath.Base(binary), hash)
	}
}
