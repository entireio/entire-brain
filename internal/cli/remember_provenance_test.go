package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/entireio/cli/transcript"
	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/command/facts"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/entireio/entire-brain/internal/factsync"
)

func TestRememberResolvesOnlyCallerSession(t *testing.T) {
	for _, resolution := range []string{"caller-env", "ancestry", "worktree", "other-worktree", "caller-ambiguous", "", "future-resolution"} {
		t.Run(resolution, func(t *testing.T) {
			t.Setenv(facts.RememberSessionEnv, "")
			fixture := newEntityIndexFixture(t)
			fixture.runner.responses[fakeCommandKey("entire", "session", "current", "--json")] = fakeCommandResponse{stdout: fmt.Sprintf(`{"session_id":"s1","resolution":%q,"last_checkpoint_id":"old-checkpoint"}`, resolution)}
			fixture.run(t, "remember", "--path", "architecture.data.flow", "The caller session is the memory source.")
			records, err := factstore.Load(fixture.storage.BrainDir)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if resolution == "caller-env" || resolution == "ancestry" {
				want = "s1"
			}
			if got := records[0].Provenance[0]; got.SessionID != want || got.CheckpointID != "" {
				t.Fatalf("anchor=%+v want session=%q and no previous checkpoint", got, want)
			}
		})
	}
}

func rememberTranscript(t *testing.T, command, output, status string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"v": 1, "type": "assistant", "agent": "claude-code", "id": "turn1", "content": []any{map[string]any{"type": "tool_use", "id": "call1", "name": "Bash", "input": map[string]any{"command": command}, "result": map[string]any{"output": output, "status": status}}}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRememberCheckpointRequiresCreationResult(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	record := hostedSyncTestFact("Keep all source conditions.", now)
	record.Origin = factstore.OriginAuthored
	record.Provenance = []factmerge.Anchor{{SessionID: "s1"}}
	saved, _ := json.MarshalIndent(record, "", "  ")
	plain := fmt.Sprintf("remembered %s [%s] %s on %s\n", record.ID, factstore.KindOrInferred(record), strings.Join(record.Paths, ","), record.Branch)
	for _, tc := range []struct {
		name, command, output, status string
		want                          bool
	}{
		{"json", "entire brain remember --json 'Keep all source conditions.'", string(saved), "success", true},
		{"text", "/tmp/entire-brain remember 'Keep all source conditions.'", plain, "success", true},
		{"shell envelope", "entire brain remember --json 'Keep all source conditions.'", "Process exited with code 0\nOutput:\n" + string(saved), "success", true},
		{"failed tool", "entire brain remember 'Keep all source conditions.'", plain, "error", false},
		{"recall output", "entire brain get " + record.ID, string(saved), "success", false},
		{"quoted command", "echo entire brain remember", plain, "success", false},
		{"other memory", "entire brain remember other", "remembered fact:other [decision] architecture.data.flow on main", "success", false},
		{"missing output", "entire brain remember x", "", "success", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := transcript.Parse(rememberTranscript(t, tc.command, tc.output, tc.status), transcript.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := transcriptRemembersRecord(lines, record, "s1"); got != tc.want {
				t.Fatalf("match=%v want %v", got, tc.want)
			}
		})
	}
	for _, agent := range []string{"claude-code", "codex", "pi"} {
		t.Run(agent, func(t *testing.T) {
			command := "entire brain remember --json 'Keep all source conditions.'"
			var raw string
			switch agent {
			case "claude-code":
				input, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call1", "name": "Bash", "input": map[string]any{"command": command}}}}})
				result, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call1", "content": string(saved)}}}})
				raw = string(input) + "\n" + string(result)
			case "codex":
				args, _ := json.Marshal(map[string]string{"cmd": command})
				input, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "exec_command", "call_id": "call1", "arguments": string(args)}})
				result, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": "call1", "output": string(saved)}})
				raw = `{"type":"session_meta","payload":{"id":"s1"}}` + "\n" + string(input) + "\n" + string(result)
			case "pi":
				input, _ := json.Marshal(map[string]any{"type": "message", "id": "m1", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "toolCall", "id": "call1", "name": "bash", "arguments": map[string]any{"command": command}}}}})
				result, _ := json.Marshal(map[string]any{"type": "message", "id": "m2", "message": map[string]any{"role": "toolResult", "toolCallId": "call1", "toolName": "bash", "isError": false, "content": []any{map[string]any{"type": "text", "text": string(saved)}}}})
				raw = `{"type":"session","id":"s1","version":3}` + "\n" + string(input) + "\n" + string(result)
			}
			lines, err := transcript.Parse([]byte(raw), transcript.Options{Agent: agent})
			if err != nil {
				t.Fatal(err)
			}
			if !transcriptRemembersRecord(lines, record, "s1") {
				t.Fatalf("native %s source not recognized: %+v", agent, lines)
			}
		})
	}
}

func TestRememberCheckpointUploadRoundTrip(t *testing.T) {
	for _, mode := range []string{"checkpoint", "manual"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(facts.RememberSessionEnv, "")
			f := newEntityIndexFixture(t)
			f.runner.responses[fakeCommandKey("entire", "session", "current", "--json")] = fakeCommandResponse{stdout: `{"session_id":"session-abc","resolution":"ancestry"}`}
			output, _ := f.run(t, "remember", "--json", "--path", "architecture.data.flow", "Remembered memories retain their origin.")
			var original factmerge.Record
			if err := json.Unmarshal([]byte(output), &original); err != nil {
				t.Fatal(err)
			}
			if original.Provenance[0].SessionID != entityFixtureSession {
				t.Fatalf("no caller session: %+v", original.Provenance)
			}
			other := hostedSyncTestFact("Another session's pending memory", f.opts.Now())
			other.Origin = factstore.OriginAuthored
			other.Provenance = []factmerge.Anchor{{SessionID: "other-session"}}
			noSession := hostedSyncTestFact("A terminal note without a session", f.opts.Now())
			noSession.Origin = factstore.OriginAuthored
			noSession.Provenance = []factmerge.Anchor{{Commit: entityFixtureCommitA}}
			if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{original, other, noSession}); err != nil {
				t.Fatal(err)
			}
			fake := &hostedFake{}
			server := newHostedFakeServer(t, fake)
			client := &factsync.HTTPServer{BaseURL: server.URL, Token: fakeJWT}
			// Upload before capture. Later provenance must produce a new upload version.
			if _, _, err := pushHostedFacts(context.Background(), f.storage, client, "repo1"); err != nil {
				t.Fatal(err)
			}
			f.writeLocalCheckpoints(t)
			f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", checkpointRefPrefix)] = fakeCommandResponse{}
			f.runner.responses[fakeCommandKey("git", "config", "--get-regexp", `^remote\..*\.promisor$`)] = fakeCommandResponse{err: stubExitError{code: 1}}
			sourcePath := checkpointPath(entityFixtureCkptB) + "/0/" + v1TranscriptFileName
			if mode == "manual" {
				root := checkpointPath(entityFixtureCkptB)
				sourcePath = root + "/0/transcript.jsonl"
				treeKey := fakeCommandKey("git", "ls-tree", "-r", "--name-only", v1MainRef)
				tree := f.runner.responses[treeKey]
				tree.stdout += sourcePath + "\n"
				f.runner.responses[treeKey] = tree
				f.runner.responses[fakeCommandKey("git", "cat-file", "-p", v1MainRef+":"+root+"/metadata.json")] = fakeCommandResponse{stdout: `{"branch":"main","sessions":[{"metadata":"` + root + `/0/metadata.json","transcript":"` + root + `/0/full.jsonl","compact_transcript":"` + sourcePath + `"}]}`}
				f.runner.responses[fakeCommandKey("git", "cat-file", "-p", v1MainRef+":"+root+"/0/full.jsonl")] = fakeCommandResponse{err: errors.New("raw source unavailable; compact source must be used")}
			}
			sourceKey := fakeCommandKey("git", "cat-file", "-p", v1MainRef+":"+sourcePath)
			source := rememberTranscript(t, "entire brain remember --json 'Remembered memories retain their origin.'", output, "success")
			f.runner.responses[sourceKey] = fakeCommandResponse{stdout: string(source)}
			f.runner.responses[fakeCommandKey("git", "log", "--all", "--format=%H%x00%cI%x00%B%x1e", "--grep", "Entire-Checkpoint:")] = fakeCommandResponse{stdout: entityFixtureCommitB + "\x002026-07-02T10:00:00Z\x00Entire-Checkpoint: " + entityFixtureCkptB + "\x1e"}
			f.runner.responses[fakeCommandKey("git", "rev-list", "main")] = fakeCommandResponse{stdout: entityFixtureCommitB + "\n"}
			if err := brainstore.WriteHostedRepoBinding(f.storage.BrainDir, brainstore.HostedRepoBinding{RepoID: "repo1", BaseURL: server.URL}); err != nil {
				t.Fatal(err)
			}
			f.runner.responses[fakeCommandKey("entire", "auth", "token")] = fakeCommandResponse{stdout: fakeJWT}
			oldWork, oldWorker := memoryPushWorkLaunch, memoryWorkerLaunch
			t.Cleanup(func() { memoryPushWorkLaunch, memoryWorkerLaunch = oldWork, oldWorker })
			memoryWorkerLaunch = func(string) error { return nil }
			memoryPushWorkLaunch = func(repoDir, branch string) error {
				_, err := execute(t, newMemoryPushWorkCommand(f.opts), "--branch", branch)
				return err
			}
			if mode == "checkpoint" {
				f.run(t, "memory", "notify", "--event", "checkpoint", "--session", "upload-trigger-session", "--branch", "main")
			} else {
				f.run(t, "memories", "sync")
			}
			got := fake.items[fake.index[original.ID]].Record
			if len(got.Provenance) != 2 || got.Provenance[1].CheckpointID != entityFixtureCkptB || got.Provenance[1].SessionID != entityFixtureSession || got.Provenance[1].Commit != entityFixtureCommitB {
				t.Fatalf("uploaded links=%+v", got.Provenance)
			}
			if !reflect.DeepEqual(got.Provenance[0], original.Provenance[0]) {
				t.Fatal("original anchor changed")
			}
			for _, rec := range []factmerge.Record{other, noSession} {
				if !reflect.DeepEqual(fake.items[fake.index[rec.ID]].Record.Provenance, rec.Provenance) {
					t.Fatal("unrelated memory linked")
				}
			}
			calls := len(f.runner.calls)
			if err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir); err != nil {
				t.Fatal(err)
			}
			for _, call := range f.runner.calls[calls:] {
				if call.name == "git" && strings.Contains(strings.Join(call.args, " "), "full.jsonl") {
					t.Fatal("already linked source read again")
				}
			}
			if _, _, err := pushHostedFacts(context.Background(), f.storage, client, "repo1"); err != nil {
				t.Fatal(err)
			}
			if fake.upsertCount() != 2 {
				t.Fatalf("repeated upload not idempotent: %d", fake.upsertCount())
			}
		})
	}
}

func TestRememberCheckpointDoesNotOverwriteConcurrentChange(t *testing.T) {
	f := newEntityIndexFixture(t)
	rec := hostedSyncTestFact("A concurrent retirement must survive", f.opts.Now())
	rec.Origin = factstore.OriginAuthored
	rec.Provenance = []factmerge.Anchor{{SessionID: "s1"}}
	changed := rec
	changed.Status = factmerge.StatusRetracted
	if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{changed}); err != nil {
		t.Fatal(err)
	}
	if err := saveRememberedCheckpoints(context.Background(), f.opts, f.storage.BrainDir, []factmerge.Record{rec}, map[string][]factmerge.Anchor{rec.ID: {{SessionID: "s1", CheckpointID: "cp1"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := factstore.Load(f.storage.BrainDir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got[0], changed) {
		t.Fatalf("concurrent change lost: %+v", got)
	}
}

func TestRememberCheckpointLeavesUnavailableSourcePending(t *testing.T) {
	for _, source := range []string{"missing", "malformed", "unrelated"} {
		t.Run(source, func(t *testing.T) {
			f := newEntityIndexFixture(t)
			f.writeLocalCheckpoints(t)
			f.runner.responses[fakeCommandKey("git", "for-each-ref", "--format=%(refname)", checkpointRefPrefix)] = fakeCommandResponse{}
			f.runner.responses[fakeCommandKey("git", "config", "--get-regexp", `^remote\..*\.promisor$`)] = fakeCommandResponse{err: stubExitError{code: 1}}
			rec := hostedSyncTestFact("A pending memory", f.opts.Now())
			rec.Origin = factstore.OriginAuthored
			rec.Provenance = []factmerge.Anchor{{SessionID: entityFixtureSession}}
			if err := factstore.Write(f.storage.BrainDir, []factmerge.Record{rec}); err != nil {
				t.Fatal(err)
			}
			key := fakeCommandKey("git", "cat-file", "-p", v1MainRef+":"+checkpointPath(entityFixtureCkptB)+"/0/"+v1TranscriptFileName)
			switch source {
			case "missing":
				f.runner.responses[key] = fakeCommandResponse{err: errors.New("missing blob")}
			case "malformed":
				f.runner.responses[key] = fakeCommandResponse{stdout: `{"v":1,"type":"assistant","agent":42,"content":[]}`}
			case "unrelated":
				f.runner.responses[key] = fakeCommandResponse{stdout: `{"v":1,"type":"user","content":"unrelated conversation"}`}
			}
			err := linkRememberedCheckpoints(context.Background(), f.opts, f.repoDir, f.storage.BrainDir)
			if source == "missing" && err == nil {
				t.Fatal("source failure not reported")
			}
			stored, loadErr := factstore.Load(f.storage.BrainDir)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if !reflect.DeepEqual(stored, []factmerge.Record{rec}) {
				t.Fatalf("invented source: %+v", stored)
			}
		})
	}
}

func TestRememberCallerLookupUnavailableKeepsMemory(t *testing.T) {
	t.Setenv(facts.RememberSessionEnv, "")
	f := newEntityIndexFixture(t)
	f.runner.responses[fakeCommandKey("entire", "session", "current", "--json")] = fakeCommandResponse{err: errors.New("old host or no captured session")}
	f.run(t, "remember", "--path", "architecture.data.flow", "Manual notes remain supported.")
	records, err := factstore.Load(f.storage.BrainDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%v err=%v", records, err)
	}
	if records[0].Provenance[0].SessionID != "" {
		t.Fatal("invented session")
	}
}
