package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSeedAgentPromptSurvivesCmdShim runs seed's agents through real cmd.exe
// (issue #322). npm installs claude and codex on Windows as .cmd shims, Go
// runs a .cmd file through cmd.exe, and cmd.exe ends the command line at the
// first newline. When the multi-line seed prompt was an argument, the agent
// got only its first line. These shims forward %* to the fake agent the same
// way npm's shims forward it to node.
func TestSeedAgentPromptSurvivesCmdShim(t *testing.T) {
	agentDir := installFakeSeedAgentBinaries(t)
	logDir := t.TempDir()
	t.Setenv("FAKE_SEED_AGENT_LOG_DIR", logDir)
	shimDir := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		shim := "@ECHO off\r\n\"" + filepath.Join(agentDir, name+".exe") + "\" %*\r\n"
		if err := os.WriteFile(filepath.Join(shimDir, name+".cmd"), []byte(shim), 0o600); err != nil {
			t.Fatalf("write %s.cmd: %v", name, err)
		}
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"claude", "codex"} {
		if got, err := exec.LookPath(name); err != nil || !strings.EqualFold(filepath.Ext(got), ".cmd") {
			t.Fatalf("LookPath(%s) = %q, %v; want the .cmd shim", name, got, err)
		}
	}

	deep := []string{"overview.md", "architecture.md", "risks.md", "maintenance-guide.md", "open-questions.md"}
	for _, tc := range []struct {
		agent, binary, phase string
		required, wantArgs   []string
	}{
		{"codex", "codex", "quick", []string{"quick-overview.md"}, []string{"exec", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--sandbox", "read-only"}},
		{"claude-code", "claude", "deep", deep, []string{"--print", "--no-session-persistence", "--setting-sources", "user", "--settings", "{\"disableAllHooks\":true}", "--strict-mcp-config", "--mcp-config", "{\"mcpServers\":{}}", "--disable-slash-commands", "--permission-mode", "dontAsk", "--tools", "", "--system-prompt-file"}},
	} {
		input := []byte(`{"schema_version":1,"phase":"` + tc.phase + `"}`)
		phase, _, err := runSeedAgentPhase(context.Background(), t.TempDir(), t.TempDir(), seedCommandOptions{agent: tc.agent}, tc.phase, time.Minute, input, tc.required)
		if err != nil {
			t.Fatalf("%s through %s.cmd: %v (warnings %q)", tc.phase, tc.binary, err, phase.Warnings)
		}
		assertFakeSeedAgentLog(t, logDir, tc.binary, tc.phase, input, tc.wantArgs)
	}
}
