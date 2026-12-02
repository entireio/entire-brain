package cli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	workspacelib "github.com/entireio/entire-brain/internal/cli/workspace"
)

func TestFactIndexRuntimeBrief(t *testing.T) { t.Parallel(); assertFactIndexRuntimeSurface(t, "brief") }
func TestFactIndexRuntimeWorkspaceSourceIsolation(t *testing.T) {
	t.Parallel()
	env := semanticTestEnv(t, t.TempDir())
	_, keyA := writeLocalWorkspaceBrainRepo(t, env, `{"text":"x"}`, "a.go", "package x\n")
	_, keyB := writeLocalWorkspaceBrainRepo(t, env, `{"text":"x"}`, "b.go", "package x\n")
	manifest := workspacelib.Manifest{SchemaVersion: workspacelib.SchemaVersion, Name: "indexed", Repos: []workspacelib.Repo{{RepoKey: keyA, Name: "a"}, {RepoKey: keyB, Name: "b"}}}
	if err := workspacelib.DefaultStore(env).WriteManifest(manifest); err != nil {
		t.Fatal(err)
	}
	before := make(map[string]string)
	for i, key := range []string{keyA, keyB} {
		brainDir := filepath.Join(env.PluginDataDir, base.RepoStoreDirName, filepath.FromSlash(key))
		record := factRecord{ID: "fact:same", Text: []string{"orion first repository", "orion second repository"}[i], Branch: "main", Status: factStatusActive, UpdatedAt: time.Unix(1, 0).UTC()}
		if err := factstore.Write(brainDir, []factRecord{record}); err != nil {
			t.Fatal(err)
		}
		padFactIndexRuntimeStore(t, brainDir, "main", 128)
		before[brainDir] = treeContentHash(t, brainDir)
	}
	opts := Options{Version: "test", Env: env, Runner: &fakeCommandRunner{responses: map[string]fakeCommandResponse{}}, Now: time.Now}
	for range 2 {
		out, err := execute(t, NewRootCommand(opts), "workspace", "query", "indexed", "orion", "--source", "fact", "--json")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{keyA + "/fact:same", keyB + "/fact:same", "orion first repository", "orion second repository"} {
			if !strings.Contains(out, want) {
				t.Fatalf("workspace lost source identity %q: %s", want, out)
			}
		}
	}
	for brainDir, hash := range before {
		if got := treeContentHash(t, brainDir); got != hash {
			t.Fatalf("retrieval changed canonical tree: %s", brainDir)
		}
		directory, err := factIndexDirectory(env, brainDir)
		if err != nil {
			t.Fatal(err)
		}
		markers, err := filepath.Glob(filepath.Join(directory, "*.lex"))
		if err != nil || len(markers) != 1 {
			t.Fatalf("workspace source cache: %v, %v", markers, err)
		}
	}
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cmd := NewRootCommand(opts)
		cmd.SetContext(ctx)
		out, err := execute(t, cmd, "workspace", "query", "indexed", "orion", "--source", "fact", "--json")
		if !errors.Is(err, context.Canceled) || strings.Contains(out, `"results"`) {
			t.Fatalf("workspace cancellation returned %v and output %q", err, out)
		}
	})
}
