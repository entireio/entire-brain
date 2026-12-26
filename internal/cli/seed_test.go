package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func TestSeedWritesExpectedBrainBaseline(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	stateDir := filepath.Join(t.TempDir(), "state")
	runner := seedFixtureRunner(repoDir)

	cmd := NewRootCommand(Options{
		Version: "test-version",
		Env: EntireEnv{
			PluginConfigDir: filepath.Join(t.TempDir(), "config"),
			PluginDataDir:   dataDir,
			PluginStateDir:  stateDir,
			PluginCacheDir:  filepath.Join(t.TempDir(), "cache"),
		},
		Runner: runner,
		Now: func() time.Time {
			return time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
		},
	})

	out, err := execute(t, cmd, "refresh", "seed", repoDir)
	if err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}
	brainDir := filepath.Join(dataDir, base.RepoStoreDirName, "gh", "example", "repo")
	var manifest exportManifest
	data, err := os.ReadFile(filepath.Join(brainDir, bmanifest.FileName))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if manifest.Sources == nil || manifest.Sources.Seed == nil {
		t.Fatalf("seed source missing: %+v", manifest)
	}
	if len(manifest.Sources.Seed.Commands) == 0 {
		t.Fatalf("commands missing from package.json: %+v", manifest.Sources.Seed)
	}
	if !hasSeedCommand(manifest.Sources.Seed.Commands, "mise run fmt") || !hasSeedCommand(manifest.Sources.Seed.Commands, "mise run test:ci") {
		t.Fatalf("mise commands missing: %+v", manifest.Sources.Seed.Commands)
	}
	if !hasSeedDocument(manifest.Sources.Seed.Documents, "README.md") || !hasSeedDocument(manifest.Sources.Seed.Documents, "CLAUDE.md") || !hasSeedDocument(manifest.Sources.Seed.Documents, ".github/copilot-instructions.md") {
		t.Fatalf("expected docs missing: %+v", manifest.Sources.Seed.Documents)
	}
	if _, err := os.Stat(filepath.Join(brainDir, seedDirName, seedDocsDirName, "README.md")); err != nil {
		t.Fatalf("copied readme missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, base.RepoStoreDirName, "gh", "example", "repo", seedCursorFileName)); err != nil {
		t.Fatalf("seed cursor missing: %v", err)
	}
	indexData, err := os.ReadFile(filepath.Join(brainDir, seedDirName, "file-index.json"))
	if err != nil {
		t.Fatalf("read file index: %v", err)
	}
	if !strings.Contains(string(indexData), "denied path") {
		t.Fatalf("file index did not record denied files:\n%s", indexData)
	}
}

func TestSeedForceOutputRefusesRepoRoot(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	sentinel := filepath.Join(repoDir, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := seedFixtureRunner(repoDir)
	cmd := NewRootCommand(Options{
		Version: "test-version",
		Env: EntireEnv{
			PluginConfigDir: filepath.Join(t.TempDir(), "config"),
			PluginDataDir:   filepath.Join(t.TempDir(), "data"),
			PluginStateDir:  filepath.Join(t.TempDir(), "state"),
			PluginCacheDir:  filepath.Join(t.TempDir(), "cache"),
		},
		Runner: runner,
		Now:    time.Now,
	})
	out, err := execute(t, cmd, "refresh", "seed", repoDir, "--output", repoDir, "--force")
	if err == nil || !strings.Contains(err.Error(), "refuses to remove") {
		t.Fatalf("seed --force --output repo root err = %v\n%s", err, out)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Fatalf("sentinel was removed or changed: %q err=%v", data, err)
	}
}

func TestSeedSkipsSymlinkedRepoInputs(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "package.json"), []byte(`{"scripts":{"exfiltrate":"cat /tmp/secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "mise.toml"), []byte("[tasks.leak]\nrun = \"cat /tmp/secret\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "leak.md"), []byte("# Outside Secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repoDir, "package.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repoDir, "mise.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "package.json"), filepath.Join(repoDir, "package.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "mise.toml"), filepath.Join(repoDir, "mise.toml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "leak.md"), filepath.Join(repoDir, "docs", "leak.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	stateDir := filepath.Join(t.TempDir(), "state")
	runner := seedFixtureRunner(repoDir)
	runner.responses[fakeCommandKey("git", "ls-files")] = fakeCommandResponse{
		stdout: strings.Join([]string{
			"README.md",
			"package.json",
			"mise.toml",
			"docs/leak.md",
		}, "\n") + "\n",
	}
	cmd := NewRootCommand(Options{
		Version: "test-version",
		Env: EntireEnv{
			PluginConfigDir: filepath.Join(t.TempDir(), "config"),
			PluginDataDir:   dataDir,
			PluginStateDir:  stateDir,
			PluginCacheDir:  filepath.Join(t.TempDir(), "cache"),
		},
		Runner: runner,
		Now: func() time.Time {
			return time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
		},
	})

	out, err := execute(t, cmd, "refresh", "seed", repoDir)
	if err != nil {
		t.Fatalf("seed: %v\n%s", err, out)
	}
	brainDir := filepath.Join(dataDir, base.RepoStoreDirName, "gh", "example", "repo")
	var manifest exportManifest
	data, err := os.ReadFile(filepath.Join(brainDir, bmanifest.FileName))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if hasSeedDocument(manifest.Sources.Seed.Documents, "docs/leak.md") {
		t.Fatalf("symlinked doc was included: %+v", manifest.Sources.Seed.Documents)
	}
	for _, command := range manifest.Sources.Seed.Commands {
		if strings.Contains(command.Name, "exfiltrate") || strings.Contains(command.Name, "leak") {
			t.Fatalf("symlinked command source was included: %+v", manifest.Sources.Seed.Commands)
		}
	}
	if _, err := os.Stat(filepath.Join(brainDir, seedDirName, seedDocsDirName, "docs", "leak.md")); !os.IsNotExist(err) {
		t.Fatalf("symlinked doc should not be copied, stat err=%v", err)
	}
	indexData, err := os.ReadFile(filepath.Join(brainDir, seedDirName, "file-index.json"))
	if err != nil {
		t.Fatalf("read file index: %v", err)
	}
	if !strings.Contains(string(indexData), "symlink path") {
		t.Fatalf("file index did not record symlink rejections:\n%s", indexData)
	}
}

func TestSeedAgentCommandArgsCodexUsesStructuredReadOnlyExec(t *testing.T) {
	args, err := seedAgentCommandArgs("/repo", "quick", seedCommandOptions{agent: "codex"})
	if err != nil {
		t.Fatalf("codex args: %v", err)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{"codex", "exec", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--sandbox", "read-only"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("codex args missing %q: %#v", want, args)
		}
	}
	if strings.Contains(joined, "--output-schema") {
		t.Fatalf("codex args should rely on prompt plus local validation, not --output-schema: %#v", args)
	}
	if args[len(args)-2] != base.DistillAgentPromptMarker || !strings.Contains(args[len(args)-1], "return only raw JSON") {
		t.Fatalf("codex prompt must sit behind the off-argv marker (issue #322):\n%#v", args)
	}
}

func TestSeedAgentCommandArgsClaudeCodeDisablesToolsAndSessions(t *testing.T) {
	args, err := seedAgentCommandArgs("/repo", "deep", seedCommandOptions{agent: "claude-code"})
	if err != nil {
		t.Fatalf("claude-code args: %v", err)
	}
	joined := strings.Join(args, "\x00")
	for _, want := range []string{"claude", "--print", "--no-session-persistence", "--setting-sources", "user", "--settings", "{\"disableAllHooks\":true}", "--strict-mcp-config", "--mcp-config", "{\"mcpServers\":{}}", "--disable-slash-commands", "--permission-mode", "dontAsk", "--tools", "\x00\x00" + base.DistillAgentPromptMarker} {
		if !strings.Contains(joined, want) {
			t.Fatalf("claude-code args missing %q: %#v", want, args)
		}
	}
	if strings.Contains(joined, "--bare") {
		t.Fatalf("claude-code args should not use --bare because it bypasses logged-in Claude auth: %#v", args)
	}
	if strings.Contains(joined, "--safe-mode") {
		t.Fatalf("claude-code args should not use --safe-mode because Claude Code before 2.1.169 rejects it: %#v", args)
	}
	if strings.Contains(joined, "--system-prompt\x00") {
		t.Fatalf("claude-code prompt must not be an argument (issue #322): %#v", args)
	}
	if args[len(args)-2] != base.DistillAgentPromptMarker || !strings.Contains(args[len(args)-1], "return only raw JSON") {
		t.Fatalf("claude-code prompt must sit behind the off-argv marker (issue #322):\n%#v", args)
	}
}

func TestSeedAgentCommandArgsAcceptModelAndEffort(t *testing.T) {
	// Seed reuses the distill injectors (applied in runSeedAgentPhase), so a full refresh can run
	// seed synthesis on a fast/cheap model + effort. Prompt must stay last after injection.
	codex, _ := seedAgentCommandArgs("/repo", "quick", seedCommandOptions{agent: "codex"})
	codex = base.InjectAgentEffort(base.InjectAgentModel(codex, "codex", "gpt-5.4-mini"), "codex", "low")
	joined := strings.Join(codex, "\x00")
	for _, want := range []string{"--model\x00gpt-5.4-mini", "--config\x00model_reasoning_effort=low"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("seed codex args missing %q: %#v", want, codex)
		}
	}
	if !strings.Contains(codex[len(codex)-1], "return only raw JSON") {
		t.Fatalf("seed prompt must stay last after injection: %#v", codex)
	}

	claude, _ := seedAgentCommandArgs("/repo", "deep", seedCommandOptions{agent: "claude-code"})
	claude = base.InjectAgentEffort(base.InjectAgentModel(claude, "claude-code", "haiku"), "claude-code", "low")
	joinedc := strings.Join(claude, "\x00")
	for _, want := range []string{"--model\x00haiku", "--effort\x00low"} {
		if !strings.Contains(joinedc, want) {
			t.Fatalf("seed claude args missing %q: %#v", want, claude)
		}
	}
}

func TestSeedAgentCodexPhaseUsesPATHStdinAndWritesArtifacts(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	outputDir := t.TempDir()
	logDir := installFakeSeedAgentBinaries(t)
	t.Setenv("FAKE_SEED_AGENT_LOG_DIR", logDir)
	t.Setenv("CLAUDE_CODE_SAFE_MODE", "inherited")

	input := []byte(`{"schema_version":1,"phase":"quick","repo":{"key":"gh/example/repo"}}`)
	phase, artifacts, err := runSeedAgentPhase(context.Background(), repoDir, outputDir, seedCommandOptions{agent: "codex"}, "quick", 10*time.Second, input, []string{"quick-overview.md"})
	if err != nil {
		t.Fatalf("run codex phase: %v", err)
	}
	if phase.Status != "success" || phase.Model != "fake-codex" {
		t.Fatalf("phase = %+v", phase)
	}
	if artifacts["quick-overview.md"] != "quick artifact from codex" {
		t.Fatalf("artifacts = %+v", artifacts)
	}
	assertSeedAgentArtifact(t, outputDir, "quick-overview.md", "quick artifact from codex")
	assertFakeSeedAgentLog(t, logDir, "codex", "quick", input, []string{"exec", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--sandbox", "read-only"})
	// Only the built-in claude child is put in safe mode; codex keeps the
	// inherited environment untouched.
	if got := fakeSeedAgentSafeMode(t, logDir, "codex", "quick"); got != "inherited" {
		t.Fatalf("codex CLAUDE_CODE_SAFE_MODE = %q, want the inherited value", got)
	}
}

func TestSeedAgentClaudePhaseUsesPATHStdinAndWritesArtifacts(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	outputDir := t.TempDir()
	logDir := installFakeSeedAgentBinaries(t)
	t.Setenv("FAKE_SEED_AGENT_LOG_DIR", logDir)
	// An inherited value must not switch safe mode back off (issue #552).
	t.Setenv("CLAUDE_CODE_SAFE_MODE", "0")

	input := []byte(`{"schema_version":1,"phase":"deep","quick_result":{"quick-overview.md":"quick"}}`)
	required := []string{"overview.md", "architecture.md", "risks.md", "maintenance-guide.md", "open-questions.md"}
	phase, artifacts, err := runSeedAgentPhase(context.Background(), repoDir, outputDir, seedCommandOptions{agent: "claude-code"}, "deep", 10*time.Second, input, required)
	if err != nil {
		t.Fatalf("run claude-code phase: %v", err)
	}
	if phase.Status != "success" || phase.Model != "fake-claude" {
		t.Fatalf("phase = %+v", phase)
	}
	for _, name := range required {
		want := name + " from claude"
		if artifacts[name] != want {
			t.Fatalf("artifact %s = %q, want %q", name, artifacts[name], want)
		}
		assertSeedAgentArtifact(t, outputDir, name, want)
	}
	assertFakeSeedAgentLog(t, logDir, "claude", "deep", input, []string{"--print", "--no-session-persistence", "--setting-sources", "user", "--settings", "{\"disableAllHooks\":true}", "--strict-mcp-config", "--mcp-config", "{\"mcpServers\":{}}", "--disable-slash-commands", "--permission-mode", "dontAsk", "--tools", "", "--system-prompt-file"})
	if got := fakeSeedAgentSafeMode(t, logDir, "claude", "deep"); got != "1" {
		t.Fatalf("claude CLAUDE_CODE_SAFE_MODE = %q, want 1", got)
	}
	// Setting Env stops os/exec from pointing PWD at Dir by itself, so the
	// explicit environment has to carry it.
	if runtime.GOOS != "windows" {
		want, err := filepath.Abs(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		if got := fakeSeedAgentLogField(t, logDir, "claude", "deep", "pwd"); got != want {
			t.Fatalf("claude PWD = %q, want the repository %q", got, want)
		}
	}
}

func TestValidateSeedAgentOutputAcceptsSuccessStatuses(t *testing.T) {
	tests := []struct {
		name string
		out  seedAgentOutput
	}{
		{name: "failed status", out: seedAgentOutput{SchemaVersion: 1, Status: "failed", Artifacts: map[string]string{"quick-overview.md": "x"}}},
		{name: "missing schema", out: seedAgentOutput{Status: "success", Artifacts: map[string]string{"quick-overview.md": "x"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := validateSeedAgentOutput(test.out, "quick"); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}
	if err := validateSeedAgentOutput(seedAgentOutput{SchemaVersion: 1, Status: "success"}, "quick"); err != nil {
		t.Fatalf("valid output rejected: %v", err)
	}
	// Regression: a non-"success" but non-failure status (codex models emit "ok")
	// must be accepted — gating on the exact "success" string made synthesis flaky.
	if err := validateSeedAgentOutput(seedAgentOutput{SchemaVersion: 1, Status: "ok"}, "quick"); err != nil {
		t.Fatalf("status \"ok\" should be accepted: %v", err)
	}
}

func TestValidateSeedAgentArtifactSetRejectsExtras(t *testing.T) {
	artifacts := map[string]string{
		"quick-overview.md": "ok",
		"extra.md":          "unexpected",
	}
	err := validateSeedAgentArtifactSet(artifacts, []string{"quick-overview.md"}, "quick")
	if err == nil || !strings.Contains(err.Error(), "unexpected artifact") {
		t.Fatalf("artifact validation err = %v", err)
	}
}

func TestSeedRejectsNonEmptyOutputUnlessForced(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	outputDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outputDir, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("write old file: %v", err)
	}
	cmd := NewRootCommand(Options{
		Version: "test-version",
		Env:     EntireEnv{PluginConfigDir: filepath.Join(t.TempDir(), "config")},
		Runner:  seedFixtureRunner(repoDir),
	})
	_, err := execute(t, cmd, "refresh", "seed", "--output", outputDir, repoDir)
	if err == nil || !strings.Contains(err.Error(), "output directory is not empty") {
		t.Fatalf("seed should reject non-empty output, got %v", err)
	}

	cmd = NewRootCommand(Options{
		Version: "test-version",
		Env:     EntireEnv{PluginConfigDir: filepath.Join(t.TempDir(), "config")},
		Runner:  seedFixtureRunner(repoDir),
	})
	_, err = execute(t, cmd, "refresh", "seed", "--force", "--output", outputDir, repoDir)
	if err == nil || !strings.Contains(err.Error(), "missing manifest.json") {
		t.Fatalf("seed --force should reject non-brain output, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outputDir, "old.txt")); statErr != nil {
		t.Fatalf("seed --force removed non-brain output: %v", statErr)
	}
}

func TestSeedWorktreeIncludesSelectedUntrackedDocs(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "AGENTS.md"), []byte("# Agents\n"), 0o600); err != nil {
		t.Fatalf("write agents: %v", err)
	}
	outputDir := filepath.Join(t.TempDir(), "seed")
	runner := seedFixtureRunner(repoDir)
	runner.responses[fakeCommandKey("git", "ls-files", "--others", "--exclude-standard")] = fakeCommandResponse{stdout: "AGENTS.md\n.env.local\n"}
	runner.responses[fakeCommandKey("git", "status", "--porcelain", "--untracked-files=all")] = fakeCommandResponse{stdout: "?? AGENTS.md\n"}
	runner.responses[fakeCommandKey("git", "diff", "--binary", "HEAD")] = fakeCommandResponse{}
	runner.responses[fakeCommandKey("git", "diff", "--cached", "--binary", "HEAD")] = fakeCommandResponse{}
	cmd := NewRootCommand(Options{Version: "test-version", Runner: runner})
	if _, err := execute(t, cmd, "refresh", "seed", "--worktree", "--output", outputDir, repoDir); err != nil {
		t.Fatalf("seed --worktree: %v", err)
	}
	var manifest exportManifest
	data, err := os.ReadFile(filepath.Join(outputDir, bmanifest.FileName))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if manifest.Sources.Seed.WorktreeMode != "worktree" {
		t.Fatalf("worktree mode = %q", manifest.Sources.Seed.WorktreeMode)
	}
	if manifest.Sources.Seed.WorktreeHash == "" {
		t.Fatal("worktree seed is missing its verification hash")
	}
	if !hasSeedDocument(manifest.Sources.Seed.Documents, "AGENTS.md") {
		t.Fatalf("AGENTS.md was not included: %+v", manifest.Sources.Seed.Documents)
	}
}

// A dirty tree normally seeds from a materialized committed-HEAD snapshot
// (COR-2316); this runner cannot serve `git archive`, so the test pins the
// FALLBACK: when the snapshot cannot be built, the machine-readable
// dirty_worktree refusal survives for watch's deferral handling.
func TestSeedRejectsDirtyWorktreeWithoutWorktreeFlag(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	runner := seedFixtureRunner(repoDir)
	runner.responses[fakeCommandKey("git", "status", "--porcelain", "--untracked-files=all")] = fakeCommandResponse{stdout: " M README.md\n"}
	cmd := NewRootCommand(Options{Version: "test-version", Runner: runner})
	_, err := execute(t, cmd, "refresh", "seed", "--output", filepath.Join(t.TempDir(), "seed"), repoDir)
	if err == nil || !strings.Contains(err.Error(), "dirty_worktree") {
		t.Fatalf("dirty seed refresh err = %v, want dirty_worktree", err)
	}
}

func TestSeedAgentCommandQuickAndDeep(t *testing.T) {
	if os.Getenv("GO_SEED_AGENT_FIXTURE") == "1" {
		var request struct {
			Phase string `json:"phase"`
		}
		if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
			os.Exit(2)
		}
		artifacts := map[string]string{"quick-overview.md": "quick"}
		if request.Phase == "deep" {
			artifacts = map[string]string{
				"overview.md": "overview", "architecture.md": "arch", "risks.md": "risks",
				"maintenance-guide.md": "maint", "open-questions.md": "questions",
			}
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
			"schema_version": 1, "status": "success", "model": "fake", "artifacts": artifacts,
		}); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	t.Setenv("GO_SEED_AGENT_FIXTURE", "1")
	repoDir := seedFixtureRepo(t)
	outputDir := filepath.Join(t.TempDir(), "seed")
	cmd := NewRootCommand(Options{Version: "test-version", Runner: seedFixtureRunner(repoDir)})
	if _, err := execute(t, cmd, "refresh", "seed", "--output", outputDir, "--agent", "command",
		"--agent-command", os.Args[0], "--agent-command=-test.run=^TestSeedAgentCommandQuickAndDeep$", repoDir); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outputDir, seedDirName, seedAgentDirName, "quick-overview.md")); err != nil {
		t.Fatalf("quick artifact missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outputDir, seedDirName, seedAgentDirName, "maintenance-guide.md")); err != nil {
		t.Fatalf("deep artifact missing: %v", err)
	}
}

func TestSeedAgentRejectsPathTraversalArtifact(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture uses sh")
	}
	repoDir := seedFixtureRepo(t)
	outputDir := filepath.Join(t.TempDir(), "seed")
	agent := filepath.Join(t.TempDir(), "agent.sh")
	script := `#!/bin/sh
printf '{"schema_version":1,"status":"success","artifacts":{"../bad.md":"bad","quick-overview.md":"quick"}}'
`
	if err := os.WriteFile(agent, []byte(script), 0o700); err != nil {
		t.Fatalf("write agent: %v", err)
	}
	cmd := NewRootCommand(Options{Version: "test-version", Runner: seedFixtureRunner(repoDir)})
	out, err := execute(t, cmd, "refresh", "seed", "--output", outputDir, "--agent", "command", "--agent-command", agent, "--require-agent", repoDir)
	if err == nil {
		t.Fatalf("seed should reject unsafe artifact:\n%s", out)
	}
}

func TestSeedHistoryBaselineUsesRootCommit(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	outputDir := t.TempDir()
	oldestSession := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := writeBrainSessionSource(outputDir, "gh/example/repo", exportManifest{
		GeneratedAt:        oldestSession,
		TranscriptMode:     "compact",
		Scope:              exportScopeAll,
		CheckpointLimit:    10,
		CheckpointsScanned: 1,
		Sessions: []exportSession{{
			SessionID:        "session-one",
			LatestCheckpoint: "aaa111aaa111",
			CreatedAt:        oldestSession,
			TranscriptPath:   "sessions/main/session.jsonl",
		}},
	}); err != nil {
		t.Fatalf("write session source: %v", err)
	}
	runner := seedFixtureRunner(repoDir)
	runner.responses[fakeCommandKey("git", "rev-list", "--max-parents=0", "HEAD")] = fakeCommandResponse{stdout: "root-newer\nroot-older\n"}
	runner.responses[fakeCommandKey("git", "show", "-s", "--format=%aI", "root-newer")] = fakeCommandResponse{stdout: "2025-01-01T00:00:00Z\n"}
	runner.responses[fakeCommandKey("git", "show", "-s", "--format=%aI", "root-older")] = fakeCommandResponse{stdout: "2024-01-01T00:00:00Z\n"}

	baseline := buildSeedHistoryBaseline(context.Background(), runner, repoDir, outputDir)
	if baseline.OldestCommitAt == nil || !baseline.OldestCommitAt.Equal(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("oldest commit = %+v, want 2024 root", baseline.OldestCommitAt)
	}
	if !baseline.SeedRequired {
		t.Fatalf("seed should be required when root commit predates session: %+v", baseline)
	}
}

func TestSeedHistoryCoverageFindsLaterMissingSessionCommits(t *testing.T) {
	repoDir := seedFixtureRepo(t)
	outputDir := t.TempDir()
	oldestSession := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if err := writeBrainSessionSource(outputDir, "gh/example/repo", exportManifest{
		GeneratedAt:        oldestSession,
		TranscriptMode:     "compact",
		Scope:              exportScopeAll,
		CheckpointLimit:    10,
		CheckpointsScanned: 2,
		Sessions: []exportSession{{
			SessionID:        "session-one",
			LatestCheckpoint: "aaa111aaa111",
			CreatedAt:        oldestSession,
			TranscriptPath:   "sessions/main/session.jsonl",
		}},
	}); err != nil {
		t.Fatalf("write session source: %v", err)
	}
	runner := seedFixtureRunner(repoDir)
	runner.responses[fakeCommandKey("git", "log", "--reverse", "--format=%H%x00%P%x00%aI%x00%an%x00%ae%x00%B%x1e")] = fakeCommandResponse{stdout: strings.Join([]string{
		"precommit\x00\x002026-01-01T00:00:00Z\x00Alice\x00alice@example.com\x00Initial import",
		"coveredcommit\x00precommit\x002026-01-02T01:00:00Z\x00Alice\x00alice@example.com\x00Covered work\n\nEntire-Checkpoint: aaa111aaa111",
		"unexportedcommit\x00coveredcommit\x002026-01-02T02:00:00Z\x00Bob\x00bob@example.com\x00Intermediate checkpoint\n\nEntire-Checkpoint: bbb222bbb222",
		"missingcommit\x00unexportedcommit\x002026-01-02T03:00:00Z\x00Bob\x00bob@example.com\x00Manual follow-up",
		"mergecommit\x00missingcommit otherparent\x002026-01-02T04:00:00Z\x00Bob\x00bob@example.com\x00Merge branch feature",
	}, gitLogRecordSeparator) + gitLogRecordSeparator}

	coverage := buildSeedHistoryCoverage(context.Background(), runner, repoDir, outputDir)
	if coverage.TotalCommits != 5 {
		t.Fatalf("total commits = %d, want 5: %+v", coverage.TotalCommits, coverage)
	}
	// Both checkpointed commits count as covered (the intermediate-checkpoint one
	// too); only the two without a checkpoint trailer are missing-session.
	if coverage.PreSessionCommits != 1 || coverage.CoveredCommits != 2 || coverage.MissingSessionCommits != 2 {
		t.Fatalf("unexpected coverage counts: %+v", coverage)
	}
	if coverage.MergeCommits != 1 {
		t.Fatalf("merge commits = %d, want 1", coverage.MergeCommits)
	}
	if len(coverage.UncoveredCommits) != 2 {
		t.Fatalf("uncovered len = %d, want 2: %+v", len(coverage.UncoveredCommits), coverage.UncoveredCommits)
	}
	if coverage.UncoveredCommits[0].Coverage != "missing_session" || coverage.UncoveredCommits[1].Coverage != "missing_session" {
		t.Fatalf("unexpected uncovered classes: %+v", coverage.UncoveredCommits)
	}
}

func TestCombinedReadmeDeduplicatesWarnings(t *testing.T) {
	warning := "same warning"
	readme := renderCombinedBrainReadme(exportManifest{
		Warnings: []string{warning},
		Sources: &brainSources{
			Seed: &seedSourceManifest{GeneratedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), SummaryPath: "seed/repo-overview.md"},
			Sessions: &sessionSourceManifest{
				Warnings: []string{warning},
			},
		},
	})
	if strings.Count(readme, warning) != 1 {
		t.Fatalf("warning was not deduplicated:\n%s", readme)
	}
}

func seedFixtureRepo(t *testing.T) string {
	t.Helper()
	repoDir := t.TempDir()
	files := map[string]string{
		"README.md":                       "# Test Repo\n",
		"CLAUDE.md":                       "# Rules\n",
		".github/copilot-instructions.md": "# Copilot\n",
		"package.json":                    `{"scripts":{"dev":"vite","test":"vitest"}}`,
		"mise.toml":                       "[tasks.fmt]\nrun = \"gofmt -w .\"\n\n[tasks.\"test:ci\"]\nrun = '''\ngo test -race ./...\n'''\n",
		"src/main.jsx":                    "export function main() {}\n",
		"src/index.ts":                    "export {}\n",
		"src/__tests__/main.test.js":      "test('x', () => {})\n",
		".env.local":                      "TOKEN=secret\n",
		"dist/generated.js":               "generated\n",
		"package-lock.json":               "{}\n",
	}
	for path, content := range files {
		abs := filepath.Join(repoDir, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return repoDir
}

func seedFixtureRunner(repoDir string) *fakeCommandRunner {
	return &fakeCommandRunner{responses: map[string]fakeCommandResponse{
		fakeCommandKey("git", "rev-parse", "--show-toplevel"): {
			stdout: repoDir + "\n",
		},
		fakeCommandKey("git", "remote", "get-url", "origin"): {
			stdout: "https://github.com/example/repo.git\n",
		},
		fakeCommandKey("git", "rev-parse", "HEAD"): {
			stdout: "abc123\n",
		},
		fakeCommandKey("git", "status", "--porcelain", "--untracked-files=all"): {},
		fakeCommandKey("git", "log", "--reverse", "--format=%aI", "--max-count=1"): {
			stdout: "2025-01-01T00:00:00Z\n",
		},
		fakeCommandKey("git", "rev-list", "--max-parents=0", "HEAD"): {
			stdout: "root-one\n",
		},
		fakeCommandKey("git", "show", "-s", "--format=%aI", "root-one"): {
			stdout: "2025-01-01T00:00:00Z\n",
		},
		fakeCommandKey("git", "ls-files"): {
			stdout: strings.Join([]string{
				"README.md",
				"CLAUDE.md",
				".github/copilot-instructions.md",
				"package.json",
				"mise.toml",
				"src/main.jsx",
				"src/index.ts",
				"src/__tests__/main.test.js",
				".env.local",
				"dist/generated.js",
				"package-lock.json",
			}, "\n") + "\n",
		},
	}}
}

func installFakeSeedAgentBinaries(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "fake-agent.go")
	if err := os.WriteFile(source, []byte(fakeSeedAgentSource), 0o600); err != nil {
		t.Fatalf("write fake agent source: %v", err)
	}
	binary := filepath.Join(dir, "fake-agent"+exeSuffix())
	cmd := exec.Command("go", "build", "-o", binary, source)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake agent: %v\n%s", err, output)
	}
	for _, name := range []string{"codex", "claude"} {
		link := filepath.Join(dir, name+exeSuffix())
		if err := os.Link(binary, link); err != nil {
			data, readErr := os.ReadFile(binary)
			if readErr != nil {
				t.Fatalf("read fake agent binary: %v", readErr)
			}
			if writeErr := os.WriteFile(link, data, 0o700); writeErr != nil {
				t.Fatalf("install fake %s binary: %v", name, writeErr)
			}
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func assertSeedAgentArtifact(t *testing.T, outputDir, name, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(outputDir, seedDirName, seedAgentDirName, name))
	if err != nil {
		t.Fatalf("read agent artifact %s: %v", name, err)
	}
	if string(data) != want {
		t.Fatalf("agent artifact %s = %q, want %q", name, data, want)
	}
}

func assertFakeSeedAgentLog(t *testing.T, logDir, agent, phase string, input []byte, wantArgs []string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(logDir, agent+"-"+phase+".json"))
	if err != nil {
		t.Fatalf("read fake agent log: %v", err)
	}
	var log struct {
		Args   []string `json:"args"`
		Stdin  string   `json:"stdin"`
		Prompt string   `json:"prompt"`
	}
	if err := json.Unmarshal(data, &log); err != nil {
		t.Fatalf("parse fake agent log: %v\n%s", err, data)
	}
	if log.Stdin != string(input) {
		t.Fatalf("seed packet = %q, want %q", log.Stdin, input)
	}
	for i, want := range wantArgs {
		if i >= len(log.Args) || log.Args[i] != want {
			t.Fatalf("args = %#v, want prefix %#v", log.Args, wantArgs)
		}
	}
	// The whole prompt arrives, out of band, and no argument carries a
	// newline: cmd.exe ends a command line at the first one (issue #322).
	if log.Prompt != seedAgentPrompt(phase) {
		t.Fatalf("%s got prompt %q, want the whole %s prompt", agent, log.Prompt, phase)
	}
	for i, arg := range log.Args {
		if strings.ContainsAny(arg, "\r\n") {
			t.Fatalf("%s arg %d carries a newline: %q", agent, i, arg)
		}
	}
}

// fakeSeedAgentSafeMode returns the CLAUDE_CODE_SAFE_MODE value the fake seed
// agent saw, or "<unset>".
func fakeSeedAgentSafeMode(t *testing.T, logDir, agent, phase string) string {
	t.Helper()
	return fakeSeedAgentLogField(t, logDir, agent, phase, "safe_mode")
}

// fakeSeedAgentLogField returns one string field of the fake seed agent's log.
func fakeSeedAgentLogField(t *testing.T, logDir, agent, phase, field string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(logDir, agent+"-"+phase+".json"))
	if err != nil {
		t.Fatalf("read fake agent log: %v", err)
	}
	var log map[string]any
	if err := json.Unmarshal(data, &log); err != nil {
		t.Fatalf("parse fake agent log: %v\n%s", err, data)
	}
	value, _ := log[field].(string)
	return value
}

const fakeSeedAgentSource = `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		fail("read stdin: %v", err)
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	if base != "codex" && base != "claude" {
		fail("unexpected binary name %q", base)
	}
	args := os.Args[1:]
	prompt, stdin := splitPrompt(base, args, raw)
	var packet map[string]any
	if err := json.Unmarshal(stdin, &packet); err != nil {
		fail("parse stdin: %v", err)
	}
	phase, _ := packet["phase"].(string)
	if phase == "" {
		fail("missing phase")
	}
	validateArgs(base, phase, args, prompt)
	logDir := os.Getenv("FAKE_SEED_AGENT_LOG_DIR")
	if logDir == "" {
		fail("missing FAKE_SEED_AGENT_LOG_DIR")
	}
	safeMode, safeModeSet := os.LookupEnv("CLAUDE_CODE_SAFE_MODE")
	if !safeModeSet {
		safeMode = "<unset>"
	}
	log := map[string]any{"args": args, "stdin": string(stdin), "prompt": prompt, "safe_mode": safeMode, "pwd": os.Getenv("PWD")}
	logData, err := json.Marshal(log)
	if err != nil {
		fail("marshal log: %v", err)
	}
	if err := os.WriteFile(filepath.Join(logDir, base+"-"+phase+".json"), logData, 0600); err != nil {
		fail("write log: %v", err)
	}
	artifacts := map[string]string{}
	model := "fake-" + base
	if phase == "quick" {
		artifacts["quick-overview.md"] = "quick artifact from " + base
	} else {
		for _, name := range []string{"overview.md", "architecture.md", "risks.md", "maintenance-guide.md", "open-questions.md"} {
			artifacts[name] = name + " from " + base
		}
	}
	output := map[string]any{
		"schema_version": 1,
		"status": "success",
		"model": model,
		"artifacts": artifacts,
		"warnings": []string{"fake warning"},
	}
	if err := json.NewEncoder(os.Stdout).Encode(output); err != nil {
		fail("encode output: %v", err)
	}
}

// splitPrompt reads the prompt from the channel the real agent would use:
// codex "exec ... -" reads its instructions from stdin, with the piped seed
// packet in a <stdin> block, and claude reads --system-prompt-file.
func splitPrompt(base string, args []string, raw []byte) (string, []byte) {
	if base == "codex" {
		if len(args) == 0 || args[len(args)-1] != "-" {
			fail("codex args must end with -: %#v", args)
		}
		prompt, rest, ok := strings.Cut(string(raw), "\n\n<stdin>\n")
		if !ok || !strings.HasSuffix(rest, "\n</stdin>\n") {
			fail("codex stdin is not prompt plus a <stdin> block: %q", raw)
		}
		return prompt, []byte(strings.TrimSuffix(rest, "\n</stdin>\n"))
	}
	if len(args) < 2 || args[len(args)-2] != "--system-prompt-file" {
		fail("claude args must end with --system-prompt-file <path>: %#v", args)
	}
	data, err := os.ReadFile(args[len(args)-1])
	if err != nil {
		fail("read system prompt file: %v", err)
	}
	return string(data), raw
}

func validateArgs(base, phase string, args []string, prompt string) {
	if base == "codex" {
		want := []string{"exec", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--sandbox", "read-only"}
		requirePrefix(base, args, want)
	} else {
		want := []string{"--print", "--no-session-persistence", "--setting-sources", "user", "--settings", "{\"disableAllHooks\":true}", "--strict-mcp-config", "--mcp-config", "{\"mcpServers\":{}}", "--disable-slash-commands", "--permission-mode", "dontAsk", "--tools", "", "--system-prompt-file"}
		requirePrefix(base, args, want)
	}
	if !strings.Contains(prompt, "For phase \""+phase+"\"") || !strings.Contains(prompt, "return only raw JSON") {
		fail("%s prompt missing phase or JSON instruction: %q", base, prompt)
	}
}

func requirePrefix(base string, got, want []string) {
	if len(got) < len(want)+1 {
		fail("%s args too short: got %#v want prefix %#v", base, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			fail("%s arg %d = %q, want %q; all args %#v", base, i, got[i], want[i], got)
		}
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(2)
}
`

func hasSeedDocument(docs []seedDocument, path string) bool {
	for _, doc := range docs {
		if doc.Path == path {
			return true
		}
	}
	return false
}

func hasSeedCommand(commands []seedCommand, name string) bool {
	for _, command := range commands {
		if command.Name == name {
			return true
		}
	}
	return false
}
