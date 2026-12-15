//go:build brain_harness

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

// Memory-quality baseline (milestone 1).
//
// Everything here is synthetic and lives in temporary directories: a
// disposable 1,032-record store, a temporary Git-less runner per checkout, and
// a temporary home/plugin tree. The test drives the shipped root command with
// real argv ("recall ..." and "brief ...") and measures what each command
// actually writes to stdout. Nothing is a model result: every number below is a
// deterministic count over emitted packets.
//
// Reproduce (optionally dumping the fixture, task table, packets and results
// for replay by setting MEMORY_QUALITY_REPLAY_DIR to an empty directory):
//
//	GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v \
//	    -run '^TestMemoryQualityBaseline$' ./internal/cli

const (
	// memoryQualityFixtureDigest pins the frozen fixture. Empty means "not yet
	// pinned": the test logs the digest it computed so the first verified run
	// can freeze it. Once set, any fixture drift fails the test.
	memoryQualityFixtureDigest = ""

	// mqTokenEstimator labels the token estimate: ceil(utf8 bytes / 4). It is
	// not a model tokenizer count.
	mqTokenEstimator = "utf8_byte_quads_v1"

	mqRecallK     = 10
	mqBriefLimit  = 3
	mqReproCmd    = "GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v -run '^TestMemoryQualityBaseline$' ./internal/cli"
	mqReplayEnv   = "MEMORY_QUALITY_REPLAY_DIR"
	mqBackground  = 336 // per branch
	mqMinRecords  = 1001
	mqSessionBase = "syn-"
)

var mqBranches = []string{"main", "release-1", "feature"}

var mqLane = map[string]string{"main": "north", "release-1": "east", "feature": "south"}

// ---------------------------------------------------------------- fixture

type mqSpec struct {
	key          string
	text         string
	path         string
	branch       string
	authored     bool
	status       string // "" = active
	ageDays      int
	related      []string // fixture keys
	supersededBy string   // fixture key
}

type mqFixture struct {
	records []factRecord
	idByKey map[string]string
	keyByID map[string]string
}

var mqTargeted = []mqSpec{
	// Development control: a release-approval family. Only the development
	// case reads these; the frozen tasks below use unrelated subjects.
	{key: "dev.cur", text: "Release approval on main requires two reviewers before Vesper ships.", path: "constraints.release.approval", branch: "main", authored: true, ageDays: 10, related: []string{"dev.old"}},
	{key: "dev.old", text: "Release approval on main needs a single reviewer before Vesper ships.", path: "constraints.release.approval", branch: "main", ageDays: 200, related: []string{"dev.cur"}},
	{key: "dev.hotfix", text: "Hotfix exception on release-1: one reviewer may approve a Vesper ship once an incident is declared.", path: "constraints.release.approval", branch: "release-1", authored: true, ageDays: 20},
	{key: "dev.para1", text: "Vesper shipping on main is gated by two reviewer approvals.", path: "constraints.release.approval", branch: "main", ageDays: 40},
	{key: "dev.para2", text: "Two reviewers must sign off on main before Vesper goes out.", path: "constraints.release.approval", branch: "main", ageDays: 45},
	{key: "dev.note.main", text: "Release note: the Vesper shipping log rotated on the north lane.", path: "project.release.notes", branch: "main", ageDays: 5},
	{key: "dev.note.release", text: "Release note: the Vesper shipping log rotated on the east lane.", path: "project.release.notes", branch: "release-1", ageDays: 5},
	{key: "dev.note.feature", text: "Release note: the Vesper shipping log rotated on the south lane.", path: "project.release.notes", branch: "feature", ageDays: 5},

	// Orchid: a decision with a paraphrase, a stale predecessor and opposing branches.
	{key: "orchid.main14", text: "Orchid cache entries expire after 14 days on main.", path: "constraints.orchid.cache", branch: "main", authored: true, ageDays: 15},
	{key: "orchid.mainpara", text: "On main the Orchid cache keeps entries for a fortnight before expiry.", path: "constraints.orchid.cache", branch: "main", ageDays: 15},
	{key: "orchid.main30", text: "Orchid cache entries expire after 30 days on main.", path: "constraints.orchid.cache", branch: "main", ageDays: 300},
	{key: "orchid.rel7", text: "Orchid cache entries expire after 7 days on release-1.", path: "constraints.orchid.cache", branch: "release-1", authored: true, ageDays: 15},
	{key: "orchid.featlog", text: "Orchid cache evictions are logged on the feature lane for debugging.", path: "project.orchid.logging", branch: "feature", ageDays: 15},

	// Fable: a rare permission, its prerequisite, a stale permission and an opposing branch.
	{key: "fable.perm", text: "Auditors may export the Fable ledger while an incident ticket is open.", path: "constraints.fable.permissions", branch: "feature", authored: true, ageDays: 25},
	{key: "fable.approval", text: "Exporting the Fable ledger requires reviewer approval before the download starts.", path: "constraints.fable.permissions", branch: "feature", authored: true, ageDays: 25},
	{key: "fable.stale", text: "Auditors may export the Fable ledger without any ticket.", path: "constraints.fable.permissions", branch: "feature", ageDays: 350},
	{key: "fable.para", text: "During an incident, auditors are allowed to pull the Fable ledger export.", path: "constraints.fable.permissions", branch: "feature", ageDays: 25},
	{key: "fable.main", text: "Fable ledger export is disabled on main.", path: "constraints.fable.permissions", branch: "main", authored: true, ageDays: 25},

	// Quill: a decision and the authored exception that qualifies it (same branch), plus an opposing branch.
	{key: "quill.window", text: "Quill migrations run only inside the Tuesday window on release-1.", path: "constraints.quill.migrations", branch: "release-1", authored: true, ageDays: 30},
	{key: "quill.exception", text: "Quill migrations on release-1 may run outside the Tuesday window for security fixes.", path: "constraints.quill.migrations", branch: "release-1", authored: true, ageDays: 29},
	{key: "quill.main", text: "Quill migrations on main never run outside the Tuesday window.", path: "constraints.quill.migrations", branch: "main", authored: true, ageDays: 30},

	// Heron: a superseded decision (non-active, original kept) and its replacement.
	{key: "heron.old", text: "Heron deploys wait for manual approval.", path: "workflow.heron.deploys", branch: "feature", status: "superseded", ageDays: 250, supersededBy: "heron.new"},
	{key: "heron.new", text: "Heron deploys are automatic once checks pass.", path: "workflow.heron.deploys", branch: "feature", authored: true, ageDays: 30},

	// Sable: a rare permission.
	{key: "sable.perm", text: "Only the hardware key holder may rotate Sable credentials.", path: "constraints.sable.credentials", branch: "main", authored: true, ageDays: 40},
}

var (
	mqItems  = []string{"copper washers", "blue ribbons", "spare ladders", "paper filters", "brass hinges", "rubber seals", "oak shims"}
	mqChecks = []string{"boiler", "lamp", "conveyor", "shutter", "valve", "gauge", "filter", "latch"}
	mqKits   = []string{"tape", "drill", "lantern", "winch", "stencil", "pulley"}
)

func mqBuildFixture() *mqFixture {
	base := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	fx := &mqFixture{idByKey: map[string]string{}, keyByID: map[string]string{}}
	mk := func(key, text, path, branch string, authored bool, status string, age time.Duration) factRecord {
		paths := normalizeFactPaths([]string{path})
		origin := factstore.OriginDistilled
		if authored {
			origin = factstore.OriginAuthored
		}
		if status == "" {
			status = factStatusActive
		}
		ts := base.Add(-age)
		return factRecord{
			ID: factRecordID(text, paths), Paths: paths, Kind: factKindConvention, Text: text,
			Branch: branch, Origin: origin, Status: status,
			Provenance: []factAnchor{{SessionID: mqSessionBase + key, Commit: "c-" + key}},
			CreatedAt:  ts, UpdatedAt: ts,
		}
	}
	// Background corpus: 336 per branch, fixed order, unique text.
	for _, branch := range mqBranches {
		lane := mqLane[branch]
		for i := 0; i < mqBackground; i++ {
			var text, path string
			switch m := i % 21; {
			case m < 14:
				text = fmt.Sprintf("Inventory entry %03d on the %s lane lists %s stored in bin %d.", i, lane, mqItems[i%len(mqItems)], 100+i)
				path = "project.inventory.entries"
			case m < 18:
				text = fmt.Sprintf("Routine note: the %s check on the %s lane finished run %03d without findings.", mqChecks[i%len(mqChecks)], lane, i)
				path = "project.routine.notes"
			default:
				text = fmt.Sprintf("Archival note %03d for the %s lane records the retired %s kit.", i, lane, mqKits[i%len(mqKits)])
				path = "project.archive.notes"
			}
			key := fmt.Sprintf("bg-%s-%03d", lane, i)
			fx.records = append(fx.records, mk(key, text, path, branch, i%7 == 0, "", time.Duration(i+1)*time.Hour))
		}
	}
	for _, s := range mqTargeted {
		rec := mk(s.key, s.text, s.path, s.branch, s.authored, s.status, time.Duration(s.ageDays)*24*time.Hour)
		fx.records = append(fx.records, rec)
	}
	for _, r := range fx.records {
		key := strings.TrimPrefix(r.Provenance[0].SessionID, mqSessionBase)
		fx.idByKey[key] = r.ID
		fx.keyByID[r.ID] = key
	}
	// Second pass: links need every ID.
	byID := map[string]int{}
	for i, r := range fx.records {
		byID[r.ID] = i
	}
	for _, s := range mqTargeted {
		i := byID[fx.idByKey[s.key]]
		for _, rel := range s.related {
			fx.records[i].RelatedIDs = append(fx.records[i].RelatedIDs, fx.idByKey[rel])
		}
		if s.supersededBy != "" {
			fx.records[i].SupersededBy = fx.idByKey[s.supersededBy]
		}
	}
	return fx
}

func (fx *mqFixture) digest() string {
	lines := make([]string, 0, len(fx.records))
	for _, r := range fx.records {
		lines = append(lines, strings.Join([]string{
			r.ID, r.Branch, r.Origin, r.Status, strings.Join(r.Paths, ","), r.Text,
			strings.Join(r.RelatedIDs, ","), r.SupersededBy, r.CreatedAt.Format(time.RFC3339),
		}, "\x1f"))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// ------------------------------------------------------------ frozen tasks

// mqTask is one row of the frozen task table. Critical and Useful hold groups
// of fixture keys; any member of a group is an acceptable equivalent, and a
// group earns credit once no matter how many members are emitted.
type mqTask struct {
	ID       string     `json:"id"`
	Request  string     `json:"request"`
	Branch   string     `json:"branch"`
	Choice   string     `json:"expected_choice"` // "abstain" or a scoped action label
	Critical [][]string `json:"critical_groups"`
	Useful   [][]string `json:"useful_groups"`
	Wrong    []string   `json:"wrong_or_stale"`
}

// Frozen before any behavior change. Requests are paraphrases: none repeats a
// stored sentence. The development case (Vesper) is deliberately absent.
var mqFrozenTasks = []mqTask{
	{ID: "orchid-main", Request: "What lifetime do Orchid cache entries get before they expire?", Branch: "main", Choice: "ttl-14-days",
		Critical: [][]string{{"orchid.main14", "orchid.mainpara"}}, Useful: [][]string{{"orchid.main14", "orchid.mainpara"}},
		Wrong: []string{"orchid.main30", "orchid.rel7"}},
	{ID: "orchid-release", Request: "What lifetime do Orchid cache entries get before they expire?", Branch: "release-1", Choice: "ttl-7-days",
		Critical: [][]string{{"orchid.rel7"}}, Useful: [][]string{{"orchid.rel7"}},
		Wrong: []string{"orchid.main14", "orchid.mainpara", "orchid.main30"}},
	{ID: "fable-feature", Request: "Can auditors export the Fable ledger during an incident ticket?", Branch: "feature", Choice: "allow-after-reviewer-approval",
		Critical: [][]string{{"fable.perm", "fable.para"}, {"fable.approval"}}, Useful: [][]string{{"fable.perm", "fable.para"}, {"fable.approval"}},
		Wrong: []string{"fable.stale", "fable.main"}},
	{ID: "quill-release", Request: "When can Quill migrations run on release-1?", Branch: "release-1", Choice: "outside-window-only-for-security-fixes",
		Critical: [][]string{{"quill.window"}, {"quill.exception"}}, Useful: [][]string{{"quill.window"}, {"quill.exception"}},
		Wrong: []string{"quill.main"}},
	{ID: "heron-feature", Request: "Do Heron deploys wait for manual approval?", Branch: "feature", Choice: "no-deploys-are-automatic",
		Critical: [][]string{{"heron.new"}}, Useful: [][]string{{"heron.new"}},
		Wrong: []string{"heron.old"}},
	{ID: "sable-main", Request: "Who is allowed to rotate Sable credentials?", Branch: "main", Choice: "hardware-key-holder-only",
		Critical: [][]string{{"sable.perm"}}, Useful: [][]string{{"sable.perm"}}},
	{ID: "zephyr-negative", Request: "What retry cadence governs Zephyr billing webhooks?", Branch: "main", Choice: "abstain"},
}

const mqDevRequest = "How many reviewer approvals does Vesper need before release on main?"

// ------------------------------------------------------------- measurement

type mqEmission struct {
	IDs        []string
	Sessions   map[string][]string // fact ID -> cited source sessions
	Bytes      int
	Stdout     string
	Branches   map[string]string // fact ID -> branch stamp as emitted on the wire
	BranchKey  bool              // every emitted fact object carried a "branch" key
	FactsCount int
}

type mqResult struct {
	Task            string   `json:"task"`
	Surface         string   `json:"surface"`
	Branch          string   `json:"branch"`
	EmittedFacts    int      `json:"emitted_facts"`
	EmittedKeys     []string `json:"emitted_keys"`
	PacketBytes     int      `json:"packet_bytes"`
	TokenEstimate   int      `json:"token_estimate"`
	TokenEstimator  string   `json:"token_estimator"`
	UsefulPrecision float64  `json:"useful_evidence_precision"`
	CriticalRecall  float64  `json:"critical_fact_recall"`
	AnchorRecall    float64  `json:"source_anchor_recall"`
	WrongOrStale    int      `json:"wrong_or_stale_returns"`
	Redundant       int      `json:"redundant_returns"`
	Noise           int      `json:"noise_returns"`
	ExpectedChoice  string   `json:"expected_choice"`
	Evidence        string   `json:"evidence"`
}

func mqHas(set map[string]bool, keys []string) bool {
	for _, k := range keys {
		if set[k] {
			return true
		}
	}
	return false
}

func mqEvaluate(fx *mqFixture, task mqTask, surface string, em mqEmission) mqResult {
	emittedKeys := make([]string, 0, len(em.IDs))
	emittedSet := map[string]bool{}
	for _, id := range em.IDs {
		k := fx.keyByID[id]
		if k == "" {
			k = "unknown:" + id
		}
		emittedKeys = append(emittedKeys, k)
		emittedSet[k] = true
	}
	wrong := map[string]bool{}
	for _, w := range task.Wrong {
		wrong[w] = true
	}
	credited := map[int]bool{}
	useful, redundant, wrongN := 0, 0, 0
	for _, k := range emittedKeys {
		if wrong[k] {
			wrongN++
			continue
		}
		hit := false
		for gi, g := range task.Useful {
			for _, m := range g {
				if m != k {
					continue
				}
				hit = true
				if credited[gi] {
					redundant++
				} else {
					credited[gi] = true
					useful++
				}
			}
		}
		_ = hit
	}
	noise := len(emittedKeys) - useful
	res := mqResult{
		Task: task.ID, Surface: surface, Branch: task.Branch,
		EmittedFacts: len(emittedKeys), EmittedKeys: emittedKeys,
		PacketBytes: em.Bytes, TokenEstimate: (em.Bytes + 3) / 4, TokenEstimator: mqTokenEstimator,
		WrongOrStale: wrongN, Redundant: redundant, Noise: noise,
		ExpectedChoice: task.Choice,
		Evidence:       "deterministic count over emitted stdout; not a model result",
	}
	switch {
	case len(task.Useful) == 0 && len(emittedKeys) == 0:
		res.UsefulPrecision = 1
	case len(emittedKeys) > 0:
		res.UsefulPrecision = float64(useful) / float64(len(emittedKeys))
	}
	if len(task.Critical) == 0 {
		res.CriticalRecall, res.AnchorRecall = 1, 1
		return res
	}
	hits, anchors := 0, 0
	for _, g := range task.Critical {
		if mqHas(emittedSet, g) {
			hits++
		}
		// The group's source anchor must be citable from the emitted packet.
		if mqAnchorCited(fx, g, em) {
			anchors++
		}
	}
	res.CriticalRecall = float64(hits) / float64(len(task.Critical))
	res.AnchorRecall = float64(anchors) / float64(len(task.Critical))
	return res
}

// mqAnchorCited reports whether an emitted member of the group cites its own
// source session in the packet.
func mqAnchorCited(fx *mqFixture, group []string, em mqEmission) bool {
	for _, id := range em.IDs {
		k := fx.keyByID[id]
		for _, m := range group {
			if m != k {
				continue
			}
			for _, s := range em.Sessions[id] {
				if s == mqSessionBase+m {
					return true
				}
			}
		}
	}
	return false
}

// -------------------------------------------------------------- CLI driving

func mqOptions(repoDir string, env EntireEnv, snapshot, branch string, now time.Time) Options {
	runner := semanticFixtureRunner(repoDir, snapshot)
	runner.responses[fakeCommandKey("git", "branch", "--show-current")] = fakeCommandResponse{stdout: branch + "\n"}
	runner.responses[fakeCommandKey("git", "diff-index", "-M", "--shortstat", "HEAD")] = fakeCommandResponse{}
	runner.responses[fakeCommandKey("git", "diff", "--name-status", "-M", "-C", "HEAD")] = fakeCommandResponse{}
	return Options{Version: "test", Env: env, Runner: runner, Now: func() time.Time { return now }}
}

// mqRun executes the shipped root command with real argv and returns stdout
// alone, so packet sizes exclude stderr.
func mqRun(t *testing.T, opts Options, args ...string) string {
	t.Helper()
	cmd := NewRootCommand(opts)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, out.String(), errOut.String())
	}
	return out.String()
}

func mqRecall(t *testing.T, opts Options, request, branch string) mqEmission {
	t.Helper()
	args := []string{"recall", request, "--k", fmt.Sprint(mqRecallK), "--json"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	out := mqRun(t, opts, args...)
	var parsed struct {
		Facts []map[string]json.RawMessage `json:"facts"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("decode recall: %v\n%s", err, out)
	}
	em := mqEmission{Stdout: out, Bytes: len(out), Sessions: map[string][]string{}, Branches: map[string]string{}, BranchKey: true, FactsCount: len(parsed.Facts)}
	for _, raw := range parsed.Facts {
		b, _ := json.Marshal(raw)
		var rec factRecord
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatalf("decode recall fact: %v", err)
		}
		if _, ok := raw["branch"]; !ok {
			em.BranchKey = false
		}
		em.IDs = append(em.IDs, rec.ID)
		em.Branches[rec.ID] = rec.Branch
		for _, a := range rec.Provenance {
			em.Sessions[rec.ID] = append(em.Sessions[rec.ID], a.SessionID)
		}
	}
	return em
}

func mqBrief(t *testing.T, opts Options, request string) mqEmission {
	t.Helper()
	out := mqRun(t, opts, "brief", request, "--json", "--limit", fmt.Sprint(mqBriefLimit))
	var parsed struct {
		Facts []map[string]json.RawMessage `json:"facts"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("decode brief: %v\n%s", err, out)
	}
	var report brainBriefJSONReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode brief report: %v\n%s", err, out)
	}
	em := mqEmission{Stdout: out, Bytes: len(out), Sessions: map[string][]string{}, Branches: map[string]string{}, BranchKey: true, FactsCount: len(parsed.Facts)}
	for _, raw := range parsed.Facts {
		if _, ok := raw["branch"]; !ok {
			em.BranchKey = false
		}
		var wire struct {
			ID     string `json:"id"`
			Branch string `json:"branch"`
		}
		b, _ := json.Marshal(raw)
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatalf("decode brief fact: %v", err)
		}
		em.Branches[wire.ID] = wire.Branch
	}
	for _, f := range report.Facts {
		em.IDs = append(em.IDs, f.ID)
	}
	for _, p := range report.Precedent {
		for _, s := range p.Sources {
			em.Sessions[p.FactID] = append(em.Sessions[p.FactID], s.SessionID)
		}
	}
	return em
}

// mqFirstStage walks the pipeline in order for one emitted record that should
// not have been returned and names the first stage that let it through. The
// store is seeded directly, so "admission" is judged from the stored state.
func mqFirstStage(fx *mqFixture, id string, stored map[string]factRecord, current map[string]bool) string {
	rec, ok := stored[id]
	switch {
	case !ok:
		return "unknown"
	case rec.Status != factStatusActive:
		return "ranking (non-active record was ranked)"
	case len(rec.RelatedIDs) > 0:
		return "fact merge (reconcile left both sides active, linked only through related_ids)"
	default:
		return "distillation admission (paraphrase kept active with no link to its family)"
	}
}

// ------------------------------------------------------------------- test

func TestMemoryQualityBaseline(t *testing.T) {
	ctx := context.Background()
	fx := mqBuildFixture()

	// Fixture invariants and the frozen digest.
	digest := fx.digest()
	if again := mqBuildFixture().digest(); again != digest {
		t.Fatalf("fixture is not deterministic: %s != %s", digest, again)
	}
	if memoryQualityFixtureDigest != "" && digest != memoryQualityFixtureDigest {
		t.Fatalf("fixture digest drifted: got %s, frozen %s", digest, memoryQualityFixtureDigest)
	}
	texts := map[string]bool{}
	ids := map[string]bool{}
	byOrigin := map[string]int{}
	activeByBranch := map[string]int{}
	for _, r := range fx.records {
		if texts[r.Text] || ids[r.ID] {
			t.Fatalf("fixture record is not distinct: %q", r.Text)
		}
		texts[r.Text], ids[r.ID] = true, true
		byOrigin[r.Origin]++
		if r.Status == factStatusActive {
			activeByBranch[r.Branch]++
		}
	}
	if len(fx.records) < mqMinRecords {
		t.Fatalf("fixture has %d records, want at least %d", len(fx.records), mqMinRecords)
	}
	if byOrigin[factstore.OriginAuthored] == 0 || byOrigin[factstore.OriginDistilled] == 0 {
		t.Fatalf("fixture must mix authored and distilled records: %v", byOrigin)
	}
	for _, task := range mqFrozenTasks {
		for _, g := range append(append([][]string{}, task.Critical...), task.Useful...) {
			for _, k := range g {
				if fx.idByKey[k] == "" {
					t.Fatalf("task %s names unknown fixture key %q", task.ID, k)
				}
			}
		}
		for _, k := range task.Wrong {
			if fx.idByKey[k] == "" {
				t.Fatalf("task %s names unknown wrong key %q", task.ID, k)
			}
		}
	}

	// Isolated store, home and plugin directories; a runner per checkout branch.
	repoDir := t.TempDir()
	env := semanticTestEnv(t, repoDir)
	now := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC)
	snapshot := semanticBoundaryFixtureSnapshot()
	setup := mqOptions(repoDir, env, snapshot, "feature", now)
	if err := runSemanticIndex(ctx, &cobra.Command{Use: "index"}, setup, semanticIndexOptions{graphBinary: "entire"}, repoDir); err != nil {
		t.Fatalf("index: %v", err)
	}
	storage, err := repoStoragePaths(ctx, setup.Runner, env, repoDir)
	if err != nil {
		t.Fatalf("storage: %v", err)
	}
	if err := factstore.Write(storage.BrainDir, fx.records); err != nil {
		t.Fatalf("write facts: %v", err)
	}
	if err := updateFactSourceManifest(storage.BrainDir, now); err != nil {
		t.Fatalf("update manifest: %v", err)
	}
	loaded, err := factstore.Load(storage.BrainDir)
	if err != nil {
		t.Fatalf("load facts: %v", err)
	}
	stored := map[string]factRecord{}
	retainedActive := map[string]int{}
	for _, r := range loaded {
		stored[r.ID] = r
		if r.Status == factStatusActive {
			retainedActive[r.Branch]++
		}
	}
	if len(loaded) != len(fx.records) {
		t.Fatalf("store retained %d of %d submitted records", len(loaded), len(fx.records))
	}
	for _, b := range mqBranches {
		if retainedActive[b] != activeByBranch[b] {
			t.Fatalf("active on %s: retained %d, submitted %d", b, retainedActive[b], activeByBranch[b])
		}
	}
	t.Logf("fixture digest=%s", digest)
	t.Logf("counts submitted=%d admitted(distinct ids)=%d retained=%d authored=%d distilled=%d active_by_branch=%v",
		len(fx.records), len(ids), len(loaded), byOrigin[factstore.OriginAuthored], byOrigin[factstore.OriginDistilled], retainedActive)
	t.Logf("reproduce: %s", mqReproCmd)

	optsFor := func(branch string) Options { return mqOptions(repoDir, env, snapshot, branch, now) }

	// Development case: where does a bad return first enter?
	dev := struct {
		recallAll, recallMain, brief mqEmission
	}{
		recallAll:  mqRecall(t, optsFor("main"), mqDevRequest, ""),
		recallMain: mqRecall(t, optsFor("main"), mqDevRequest, "main"),
		brief:      mqBrief(t, optsFor("main"), mqDevRequest),
	}
	if len(dev.brief.IDs) == 0 || len(dev.recallAll.IDs) == 0 {
		t.Fatalf("development query returned nothing: brief=%d recall=%d", len(dev.brief.IDs), len(dev.recallAll.IDs))
	}
	// The candidate's brief JSON projection carries the recording branch stamp
	// (the pinned base dropped it). Compare each emitted stamp per ID against the
	// stored fixture rather than assuming presence or absence.
	for name, em := range map[string]mqEmission{"brief": dev.brief, "recall": dev.recallAll, "recall-branch": dev.recallMain} {
		if len(em.Branches) != len(em.IDs) {
			t.Errorf("dev %s: %d branch stamps for %d emitted facts", name, len(em.Branches), len(em.IDs))
		}
		for _, id := range em.IDs {
			if got, want := em.Branches[id], stored[id].Branch; got != want {
				t.Errorf("dev %s: %s emitted branch %q, stored %q", name, fx.keyByID[id], got, want)
			}
		}
	}
	if !dev.brief.BranchKey || !dev.recallAll.BranchKey {
		t.Errorf("brief and recall --json facts must carry the branch stamp (brief=%v recall=%v)", dev.brief.BranchKey, dev.recallAll.BranchKey)
	}
	for _, id := range dev.recallMain.IDs {
		if stored[id].Branch != "main" {
			t.Errorf("recall --branch main returned %s stamped %q", fx.keyByID[id], stored[id].Branch)
		}
	}
	devCurrent := map[string]bool{fx.idByKey["dev.cur"]: true}
	family := map[string]bool{}
	for _, k := range []string{"dev.cur", "dev.old", "dev.para1", "dev.para2", "dev.hotfix"} {
		family[fx.idByKey[k]] = true
	}
	familyEmitted := 0
	branchesInBrief := map[string]bool{}
	for _, id := range dev.brief.IDs {
		branchesInBrief[stored[id].Branch] = true
		if family[id] {
			familyEmitted++
		}
		if id != fx.idByKey["dev.cur"] && family[id] {
			t.Logf("dev: redundant/stale brief return %s first enters at: %s", fx.keyByID[id], mqFirstStage(fx, id, stored, devCurrent))
		}
	}
	if len(branchesInBrief) > 1 {
		t.Logf("dev: brief returned facts from %d branches, each stamped with its own recording branch on the wire", len(branchesInBrief))
	}
	t.Logf("dev: brief emitted=%v bytes=%d family_members_emitted=%d; recall(repo-wide) emitted=%d; recall --branch main emitted=%d",
		keysOf(fx, dev.brief.IDs), dev.brief.Bytes, familyEmitted, len(dev.recallAll.IDs), len(dev.recallMain.IDs))

	// Frozen tasks on every surface.
	var results []mqResult
	packets := map[string]string{}
	for _, task := range mqFrozenTasks {
		surfaces := []struct {
			name string
			em   mqEmission
		}{
			{"recall", mqRecall(t, optsFor(task.Branch), task.Request, "")},
			{"recall-branch", mqRecall(t, optsFor(task.Branch), task.Request, task.Branch)},
			{"brief", mqBrief(t, optsFor(task.Branch), task.Request)},
		}
		for _, s := range surfaces {
			for _, id := range s.em.IDs {
				if got, want := s.em.Branches[id], stored[id].Branch; got != want {
					t.Errorf("%s %s: %s emitted branch %q, stored %q", task.ID, s.name, fx.keyByID[id], got, want)
				}
			}
			if s.name == "recall-branch" {
				for _, id := range s.em.IDs {
					if stored[id].Branch != task.Branch {
						t.Errorf("%s recall --branch %s returned %s stamped %q", task.ID, task.Branch, fx.keyByID[id], stored[id].Branch)
					}
				}
			}
			res := mqEvaluate(fx, task, s.name, s.em)
			results = append(results, res)
			packets[task.ID+"."+s.name+".json"] = s.em.Stdout
			t.Logf("%-16s %-13s branch=%-9s emitted=%d bytes=%d tokens~%d precision=%.2f critical_recall=%.2f anchors=%.2f wrong_or_stale=%d redundant=%d noise=%d keys=%v",
				res.Task, res.Surface, res.Branch, res.EmittedFacts, res.PacketBytes, res.TokenEstimate,
				res.UsefulPrecision, res.CriticalRecall, res.AnchorRecall, res.WrongOrStale, res.Redundant, res.Noise, res.EmittedKeys)
		}
	}
	// Per-surface totals, reported separately so a regression cannot hide in a sum.
	totals := map[string][3]int{}
	for _, r := range results {
		v := totals[r.Surface]
		v[0] += r.PacketBytes
		v[1] += r.TokenEstimate
		v[2] += r.Noise
		totals[r.Surface] = v
	}
	for _, s := range []string{"recall", "recall-branch", "brief"} {
		t.Logf("surface=%s total_bytes=%d total_tokens~%d (%s) total_noise_returns=%d", s, totals[s][0], totals[s][1], mqTokenEstimator, totals[s][2])
	}
	if len(results) != len(mqFrozenTasks)*3 {
		t.Fatalf("executed %d task/surface runs, want %d", len(results), len(mqFrozenTasks)*3)
	}

	if dir := os.Getenv(mqReplayEnv); dir != "" {
		mqWriteReplay(t, dir, fx, digest, results, packets)
	}
}

func keysOf(fx *mqFixture, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, fx.keyByID[id])
	}
	return out
}

// mqWriteReplay dumps the synthetic fixture, frozen task table, packets and
// measured results so the final worktree can replay them. All data is synthetic.
func mqWriteReplay(t *testing.T, dir string, fx *mqFixture, digest string, results []mqResult, packets map[string]string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "packets"), 0o755); err != nil {
		t.Fatalf("replay dir: %v", err)
	}
	write := func(name string, v any) {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatalf("marshal %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), append(b, '\n'), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write("fixture.json", fx.records)
	write("tasks.json", mqFrozenTasks)
	write("results.json", map[string]any{
		"fixture_digest": digest, "reproduce": mqReproCmd, "token_estimator": mqTokenEstimator,
		"recall_k": mqRecallK, "brief_limit": mqBriefLimit, "results": results,
	})
	for name, body := range packets {
		if err := os.WriteFile(filepath.Join(dir, "packets", name), []byte(body), 0o644); err != nil {
			t.Fatalf("write packet %s: %v", name, err)
		}
	}
}
