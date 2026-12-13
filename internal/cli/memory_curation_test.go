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
)

// Exercise normal extraction, stage, reconciliation, cache and the on-disk
// store. Counting rendered results would miss unbounded growth.
func TestAutomaticMemoryAdmission(t *testing.T) {
	now := time.Date(2026, 6, 4, 12, 0, 0, 0, time.UTC)
	dir := writeSingleSessionFixture(t, now, "one test session\n")
	calls := 0
	rule := "Export requires two approvals unless the tenant is on legal hold."
	run := func(_ context.Context, _ string, _ []string, _ []byte, _ time.Duration) (string, error) {
		calls++
		var out strings.Builder
		for i := 1; i <= 7; i++ {
			fmt.Fprintf(&out, "project.ci_cd.pipeline\tThe agent ran %d tests successfully.\n", i)
		}
		fmt.Fprintf(&out, "invariant\tworkflow.testing.rules\t%s\n", rule)
		return out.String(), nil
	}
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, run: run, maxChunkBytes: defaultDistillChunkSize, timeout: time.Minute}
	repo := t.TempDir()
	for range 2 {
		if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now); err != nil {
			t.Fatal(err)
		}
		rows, err := factstore.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Text != rule || rows[0].Status != factStatusActive || len(rows[0].Provenance) != 1 {
			t.Fatalf("wanted only the late constraint on disk, got %d records", len(rows))
		}
	}
	if calls != 1 {
		t.Fatalf("cache or admission failed, got %d model calls", calls)
	}
}

func TestCurationLargeGeneration(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	taxonomy := factstore.DefaultTaxonomy(now)
	var rows []factRecord
	for i := range 250 {
		input := fmt.Sprintf("project.ci_cd.pipeline\tThe agent ran %d tests successfully.\nworkflow.testing.rules\tAll %d tests passed.\nproject.tooling.stack\tThe assistant opened file%d.go.\nproject.ci_cd.pipeline\tBuild #%d succeeded.\n", i+1, i+2, i, i)
		if i%10 == 0 {
			input += fmt.Sprintf("invariant\tconstraints.storage.retention\tTenant %d must retain signed approvals for %d days.\n", i, i+30)
		}
		facts, _ := distilledFactsFromOutput(input, taxonomy, factAnchor{SessionID: fmt.Sprint(i)}, "main", now)
		rows = append(rows, facts...)
	}
	t.Logf("generated lines 1025, admitted %d", len(rows))
	if len(rows) != 25 {
		t.Fatalf("admitted %d, expected 25 distinct rules", len(rows))
	}
	for _, row := range rows {
		if row.Kind != "invariant" {
			t.Fatal(row.Text)
		}
	}
}
func TestCurationCommandsAndRetention(t *testing.T) {
	f := newVerifyFixture(t)
	var rows []factRecord
	add := func(text, path, kind, origin string) {
		row := factsStatusTestFact(text, "main", origin, factStatusActive, f.now, []factAnchor{{SessionID: fmt.Sprintf("s%d", len(rows)), Line: 1, Transcript: "sessions/test.jsonl"}})
		row.Paths = []string{path}
		row.Kind = kind
		row.ID = factRecordID(text, row.Paths)
		rows = append(rows, row)
	}
	for i := range 1050 {
		add(fmt.Sprintf("The agent reviewed export widget number %d.", i), "project.ui.widgets", "decision", "distilled")
	}
	add("Exports require written approval unless the customer opted out.", "constraints.export.permissions", "invariant", "distilled")
	add("Never bypass the export audit because receipts are immutable.", "constraints.export.audit", "invariant", "distilled")
	add("The courier cache must remain disabled because of stale invoices.", "architecture.cache.consistency", "invariant", "distilled")
	add("The user opened model.go.", "project.tooling.stack", "decision", "authored")
	add("The canonical packaging guide.", "workflow.build.guide", "convention", "imported")
	add("Never reuse withdrawn instructions.", "constraints.export.legacy", "invariant", "distilled")
	rows[len(rows)-1].Status = factStatusRetracted
	rows[0].Branch = "release"
	f.writeFacts(t, "main", rows)
	read := func() []byte {
		data, err := os.ReadFile(filepath.Join(f.brainDir, factstore.RepositoryPath))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := read()
	run := func(args ...string) string {
		out, err := execute(t, NewRootCommand(f.opts), args...)
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return out
	}
	preview := run("memories", "curate", "--budget", "3", "--json")
	var r curationReport
	if err := json.Unmarshal([]byte(preview), &r); err != nil {
		t.Fatal(err)
	}
	if r.Action != "preview" || r.Active != 1055 || r.Selected != 3 || r.Pinned != 2 || r.Deferred != 1050 || len(r.Topics) != 4 {
		t.Fatal(preview)
	}
	if n, err := factstore.ReadBudget(f.brainDir); n != 0 || err != nil {
		t.Fatalf("preview changed policy: %d %v", n, err)
	}
	run("memories", "curate", "--apply", "--budget", "3")
	if got := run("memories", "tree", "--json", "--leaves", "10"); !strings.Contains(got, "written approval") || !strings.Contains(got, "courier cache") || !strings.Contains(got, "opened model.go") || !strings.Contains(got, "packaging guide") || strings.Contains(got, "widget number") || strings.Contains(got, "withdrawn instructions") {
		t.Fatal(got)
	}
	if got := run("recall", "widget", "--branch", "release", "--json", "--no-global"); !strings.Contains(got, rows[0].ID) {
		t.Fatalf("branch memory hidden: %s", got)
	}
	recall := run("recall", "export", "--json", "--no-global")
	if strings.Contains(recall, "widget number") || !strings.Contains(recall, "written approval") || !strings.Contains(recall, rows[1050].ID) {
		t.Fatal(recall)
	}
	if got := run("recall", "widget", "--all", "--json", "--no-global"); !strings.Contains(got, "widget number") {
		t.Fatal(got)
	}
	run("memories", "curate", "--reset")
	if got := run("recall", "widget", "--json", "--no-global"); !strings.Contains(got, "widget number") {
		t.Fatal(got)
	}
	if !bytes.Equal(before, read()) {
		t.Fatal("curation modified durable evidence")
	}
	t.Logf("before %d active; curated %d in %d topics; all %d stored rows unchanged", r.Active, r.Selected+r.Pinned, len(r.Topics), r.Stored)
}

func TestCurationDistillAtBudget(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	dir := writeSingleSessionFixture(t, now, "new session\n")
	old := factsStatusTestFact("The team chose SQLite for offline access.", "main", "distilled", factStatusActive, now, []factAnchor{{SessionID: "old", Line: 1}})
	if err := factstore.Write(dir, []factRecord{old}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, factstore.CurationPath), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, maxChunkBytes: defaultDistillChunkSize, timeout: time.Minute,
		run: func(context.Context, string, []string, []byte, time.Duration) (string, error) {
			return strings.Repeat("decision\tproject.tooling.stack\tThe assistant reviewed patch #17.\n", 6) + "invariant\tconstraints.accounts.login\tNever share the recovery code.\n", nil
		}}
	if _, err := runDistillForBrain(context.Background(), t.TempDir(), dir, opts, now); err != nil {
		t.Fatal(err)
	}
	stored, err := factstore.Load(dir)
	if err != nil || len(stored) != 2 {
		t.Fatalf("got %d rows, %v", len(stored), err)
	}
	current, err := factstore.LoadForAgent(dir, "")
	if err != nil || len(current) != 1 || current[0].Text != "Never share the recovery code." {
		t.Fatalf("current %v, %v", current, err)
	}
}

func TestCurationKeepsExplanations(t *testing.T) {
	for _, text := range []string{"We removed password login for all production tenants.", "The agent ran 10 tests successfully because the stale lock was released.", "Tests passed only if the launcher used a private home.", "The developer updated the schema to avoid lost writes.", "The assistant fixed serialization. Never write partial output.", "The user prefers that tests run offline.", "The agent implemented a retry limit unless the user opts out."} {
		if factstore.ActivityOnly(text) {
			t.Fatalf("would omit %q", text)
		}
	}
}
func TestCurationAcrossChunks(t *testing.T) {
	now := time.Unix(1730000000, 0).UTC()
	dir := writeSingleSessionFixture(t, now, strings.Repeat("user request with enough characters for its own chunk\n", 25))
	if err := os.MkdirAll(filepath.Join(dir, "facts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, factstore.CurationPath), []byte("96\n"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	opts := distillCommandOptions{agent: "command", agentCommand: []string{"fake"}, maxChunkBytes: 60, timeout: time.Minute, concurrency: 1, flushEvery: 2,
		run: func(_ context.Context, _ string, _ []string, input []byte, _ time.Duration) (string, error) {
			var line int
			if _, err := fmt.Sscanf(string(input), "%d", &line); err != nil {
				return "", fmt.Errorf("unexpected secondary call")
			}
			calls++
			if line == 25 {
				return "invariant\tconstraints.export.permissions\tNever release private exports without approval.\n", nil
			}
			if line == 24 {
				return "decision\tarchitecture.data.flow\tUse the ledger because retries must be idempotent.\n", nil
			}
			return fmt.Sprintf("decision\tproject.tasks.general\tIteration %d produced version v%d.\n", line, line), nil
		}}
	repo := t.TempDir()
	for pass := range 3 {
		opts.force = pass == 2
		if _, err := runDistillForBrain(context.Background(), repo, dir, opts, now); err != nil {
			t.Fatal(err)
		}
		rows, err := factstore.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if calls != []int{25, 25, 50}[pass] || len(rows) != 2 {
			t.Fatalf("25 input chunks, %d extractions, %d records", calls, len(rows))
		}
		lines := map[int]bool{}
		for _, r := range rows {
			if r.Status != factStatusActive || len(r.Provenance) != 1 {
				t.Fatal(r)
			}
			lines[r.Provenance[0].Line] = true
		}
		if !lines[24] || !lines[25] {
			t.Fatalf("lost the late decisions: %v", lines)
		}
	}
}
func TestCurationExceptionReserveAndRepeat(t *testing.T) {
	var rows []factRecord
	for i := range 45 {
		r := factsStatusTestFact(fmt.Sprintf("Batch %d must use a private folder.", i), "main", "distilled", factStatusActive, time.Unix(int64(i), 0), []factAnchor{{SessionID: "test", Line: i + 1}})
		r.Kind = "invariant"
		rows = append(rows, r)
	}
	var shortlist []factRecord
	for _, r := range rows {
		shortlist, _, _ = factstore.SelectSession(shortlist, []factRecord{r}, nil, 96)
	}
	if len(shortlist) != 3 {
		t.Fatalf("expected two choices and one constraint reserve, got %d", len(shortlist))
	}
	// Presenting the same proposals again must not gradually admit the rest.
	known := map[string]bool{}
	for _, r := range shortlist {
		known[r.ID] = true
	}
	var again []factRecord
	for _, r := range rows {
		again, _, _ = factstore.SelectSession(again, []factRecord{r}, known, 96)
	}
	if len(again) != 3 {
		t.Fatal(len(again))
	}
	for _, r := range again {
		if !known[r.ID] {
			t.Fatal("replay selected a previously omitted ID")
		}
	}
}
