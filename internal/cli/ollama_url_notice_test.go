package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestResolveRefreshAgentNotesIgnoredOllamaURL covers issue #328's last fix
// bullet: with ENTIRE_BRAIN_OLLAMA_URL set, auto-selection still picks a cloud
// agent, and the user has to be told that their Ollama URL went unused.
func TestResolveRefreshAgentNotesIgnoredOllamaURL(t *testing.T) {
	clearAgentHarnessEnv(t)
	const note = "ENTIRE_BRAIN_OLLAMA_URL is set but not used"
	resolve := func(available ...string) string {
		t.Helper()
		var out bytes.Buffer
		resolveRefreshAgentAnnounced(context.Background(), agentAvailability(available...), t.TempDir(), "", &out)
		return out.String()
	}

	t.Setenv(ollamaURLEnv, "http://127.0.0.1:11434/api/generate")
	got := resolve("codex")
	for _, want := range []string{"agent: auto-selected codex", "agent: note: " + note, "auto-selection picked codex", "distill uses it with --agent ollama --model <name>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("loopback URL ignored by auto: output does not mention %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "auto-selected") > strings.Index(got, note) {
		t.Fatalf("the note must follow the auto-selected line:\n%s", got)
	}

	// The issue's own setup: a LAN URL. --agent ollama refuses that, so the
	// note must not send the user to it, and the URL itself is not echoed.
	t.Setenv(ollamaURLEnv, "http://user:secret@192.168.1.20:11434/api/generate")
	got = resolve("claude")
	if !strings.Contains(got, note) || !strings.Contains(got, "--agent ollama would refuse this URL") {
		t.Fatalf("LAN URL ignored by auto: note missing or points at a flag that fails:\n%s", got)
	}
	if strings.Contains(got, "--model <name>") {
		t.Fatalf("LAN URL: the note suggested --agent ollama, which refuses it:\n%s", got)
	}
	if strings.Contains(got, "192.168") || strings.Contains(got, "secret") {
		t.Fatalf("the note echoed the URL, which may carry credentials:\n%s", got)
	}

	// No cloud agent was picked, so nothing was ignored in favor of one.
	if got := resolve(); strings.Contains(got, note) {
		t.Fatalf("no agent found, yet the note fired:\n%s", got)
	}

	// Unset or blank: nothing to say.
	t.Setenv(ollamaURLEnv, "  ")
	if got := resolve("codex"); strings.Contains(got, note) {
		t.Fatalf("a blank %s produced the note:\n%s", ollamaURLEnv, got)
	}
}

func TestIgnoredOllamaURLNoticeOnlyForCloudAgents(t *testing.T) {
	t.Setenv(ollamaURLEnv, "http://localhost:11434/api/generate")
	for _, agent := range []string{"", "none", "ollama"} {
		if notice := ignoredOllamaURLNotice(agent); notice != "" {
			t.Fatalf("agent %q got a notice: %q", agent, notice)
		}
	}
	for _, agent := range []string{"codex", "claude-code"} {
		if notice := ignoredOllamaURLNotice(agent); !strings.Contains(notice, agent) {
			t.Fatalf("agent %q: notice %q does not name the agent", agent, notice)
		}
	}
	t.Setenv(ollamaURLEnv, "not a url %zz")
	if notice := ignoredOllamaURLNotice("codex"); !strings.Contains(notice, "would refuse this URL") {
		t.Fatalf("an unparseable URL must get the refusal wording: %q", notice)
	}
}

// TestSetupWarnsWhenAutoIgnoresOllamaURL is the setup half: setup pins the
// auto-selected agent into the watch plan, so it is the place a user who set
// the URL would otherwise end up on a cloud agent for good, unwarned.
func TestSetupWarnsWhenAutoIgnoresOllamaURL(t *testing.T) {
	t.Setenv(ollamaURLEnv, "http://127.0.0.1:11434/api/generate")
	run := func(agent string) setupReport {
		t.Helper()
		f := newSetupTestFixture(t)
		rec := &recordedSetup{agent: "codex"}
		opts := defaultSetupOptions()
		opts.agent = agent
		opts.json = true
		opts.noDaemon = true
		opts.noBackfill = true
		out := &bytes.Buffer{}
		if err := runSetup(context.Background(), setupTestCommand(t, out, opts), f.opts, opts, f.repoDir, rec.steps(f)); err != nil {
			t.Fatal(err)
		}
		var report setupReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("parse setup JSON: %v\n%s", err, out.String())
		}
		return report
	}

	report := run("auto")
	if !strings.Contains(strings.Join(report.Warnings, "\n"), "ENTIRE_BRAIN_OLLAMA_URL is set but not used: auto-selection picked codex") {
		t.Fatalf("auto picked codex with an Ollama URL set, but setup did not say so: %+v", report.Warnings)
	}

	// A user who typed --agent codex chose it; there is nothing to point out.
	report = run("codex")
	if strings.Contains(strings.Join(report.Warnings, "\n"), ollamaURLEnv) {
		t.Fatalf("an explicit --agent codex got the auto-selection warning: %+v", report.Warnings)
	}
}
