//go:build brain_harness

package cli

import (
	"context"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

// Memory-quality consumer replay (milestone 2).
//
// The frozen requests from the baseline run twice over the same isolated
// fixture, limits, clock and output format, through the shipped `recall` and
// `brief` commands: once with the legacy ordering (briefBranchScope off) and once with the candidate. Every figure is a
// deterministic count over emitted stdout, not a model result.
//
//	GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v \
//	    -run '^TestMemoryQualityConsumerReplay$' ./internal/cli

var mqSurfaces = []string{"recall", "recall-branch", "brief"}

type mqCell struct {
	res mqResult
	em  mqEmission
}

type mqStore struct {
	fx       *mqFixture
	repoDir  string
	env      EntireEnv
	snapshot string
	now      time.Time
	brainDir string
}

func mqSetupStore(t *testing.T) *mqStore {
	t.Helper()
	ctx := context.Background()
	fx := mqBuildFixture()
	if memoryQualityFixtureDigest != "" && fx.digest() != memoryQualityFixtureDigest {
		t.Fatalf("fixture digest drifted: got %s, frozen %s", fx.digest(), memoryQualityFixtureDigest)
	}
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
	return &mqStore{fx: fx, repoDir: repoDir, env: env, snapshot: snapshot, now: now, brainDir: storage.BrainDir}
}

func (s *mqStore) opts(branch string) Options {
	return mqOptions(s.repoDir, s.env, s.snapshot, branch, s.now)
}

// mqMeasureAll runs every frozen task on every surface under the current
// ranking configuration.
func mqMeasureAll(t *testing.T, s *mqStore) map[string]mqCell {
	t.Helper()
	out := map[string]mqCell{}
	for _, task := range mqFrozenTasks {
		for _, surface := range mqSurfaces {
			var em mqEmission
			switch surface {
			case "recall":
				em = mqRecall(t, s.opts(task.Branch), task.Request, "")
			case "recall-branch":
				em = mqRecall(t, s.opts(task.Branch), task.Request, task.Branch)
			default:
				em = mqBrief(t, s.opts(task.Branch), task.Request)
			}
			out[task.ID+"/"+surface] = mqCell{res: mqEvaluate(s.fx, task, surface, em), em: em}
		}
	}
	return out
}

func mqWithConfig(scope bool, f func()) {
	prevScope := briefBranchScope
	briefBranchScope = scope
	defer func() { briefBranchScope = prevScope }()
	f()
}

// mqOutOfScope counts emitted facts stamped with a branch other than the
// checkout's.
func mqOutOfScope(stored map[string]factRecord, task mqTask, em mqEmission) int {
	n := 0
	for _, id := range em.IDs {
		if b := stored[id].Branch; b != "" && b != task.Branch {
			n++
		}
	}
	return n
}

func TestMemoryQualityConsumerReplay(t *testing.T) {
	s := mqSetupStore(t)
	loaded, err := factstore.Load(s.brainDir)
	if err != nil {
		t.Fatalf("load facts: %v", err)
	}
	stored := map[string]factRecord{}
	active := map[string]int{}
	for _, r := range loaded {
		stored[r.ID] = r
		if r.Status == factStatusActive {
			active[r.Branch]++
		}
	}
	submitted := len(s.fx.records)
	t.Logf("fixture digest=%s submitted=%d retained=%d active_by_branch=%v", s.fx.digest(), submitted, len(loaded), active)

	var legacy, cand map[string]mqCell
	mqWithConfig(false, func() { legacy = mqMeasureAll(t, s) })
	mqWithConfig(true, func() { cand = mqMeasureAll(t, s) })

	taskByID := map[string]mqTask{}
	for _, task := range mqFrozenTasks {
		taskByID[task.ID] = task
	}

	type tot struct{ bytes, tokens, wrong, noise, outOfScope, emitted int }
	totals := map[string]*[2]tot{}
	for _, surface := range mqSurfaces {
		totals[surface] = &[2]tot{}
	}
	for _, task := range mqFrozenTasks {
		for _, surface := range mqSurfaces {
			key := task.ID + "/" + surface
			l, c := legacy[key], cand[key]
			for i, cell := range []mqCell{l, c} {
				tt := &totals[surface][i]
				tt.bytes += cell.res.PacketBytes
				tt.tokens += cell.res.TokenEstimate
				tt.wrong += cell.res.WrongOrStale
				tt.noise += cell.res.Noise
				tt.emitted += cell.res.EmittedFacts
				tt.outOfScope += mqOutOfScope(stored, task, cell.em)
			}
			t.Logf("%-16s %-13s legacy: n=%d bytes=%d prec=%.2f recall=%.2f wrong=%d noise=%d %v | candidate: n=%d bytes=%d prec=%.2f recall=%.2f wrong=%d noise=%d %v",
				task.ID, surface,
				l.res.EmittedFacts, l.res.PacketBytes, l.res.UsefulPrecision, l.res.CriticalRecall, l.res.WrongOrStale, l.res.Noise, l.res.EmittedKeys,
				c.res.EmittedFacts, c.res.PacketBytes, c.res.UsefulPrecision, c.res.CriticalRecall, c.res.WrongOrStale, c.res.Noise, c.res.EmittedKeys)

			// Nothing may get worse on any task or surface.
			if c.res.CriticalRecall < l.res.CriticalRecall {
				t.Errorf("%s: critical recall fell %.2f -> %.2f (legacy %v, candidate %v)", key, l.res.CriticalRecall, c.res.CriticalRecall, l.res.EmittedKeys, c.res.EmittedKeys)
			}
			if c.res.AnchorRecall < l.res.AnchorRecall {
				t.Errorf("%s: source anchor recall fell %.2f -> %.2f", key, l.res.AnchorRecall, c.res.AnchorRecall)
			}
			if c.res.WrongOrStale > l.res.WrongOrStale {
				t.Errorf("%s: wrong/stale returns rose %d -> %d", key, l.res.WrongOrStale, c.res.WrongOrStale)
			}
			if c.res.UsefulPrecision+1e-9 < l.res.UsefulPrecision {
				t.Errorf("%s: useful-evidence precision fell %.2f -> %.2f", key, l.res.UsefulPrecision, c.res.UsefulPrecision)
			}
			if c.res.Noise > l.res.Noise {
				t.Errorf("%s: noise returns rose %d -> %d", key, l.res.Noise, c.res.Noise)
			}
			// Source evidence resolves: every emitted ID is an original stored record.
			for _, id := range c.em.IDs {
				if _, ok := stored[id]; !ok {
					t.Errorf("%s: emitted %s is not an original stored record", key, id)
				}
			}
		}
		// Abstention tasks still execute and still return nothing.
		if task.Choice == "abstain" {
			for _, surface := range mqSurfaces {
				if n := cand[task.ID+"/"+surface].res.EmittedFacts; n != 0 {
					t.Errorf("%s/%s: abstention task emitted %d facts", task.ID, surface, n)
				}
			}
		}
	}
	for _, surface := range mqSurfaces {
		l, c := totals[surface][0], totals[surface][1]
		t.Logf("surface=%-13s legacy: emitted=%d bytes=%d tokens~%d(%s) wrong=%d noise=%d out_of_scope=%d | candidate: emitted=%d bytes=%d tokens~%d wrong=%d noise=%d out_of_scope=%d",
			surface, l.emitted, l.bytes, l.tokens, mqTokenEstimator, l.wrong, l.noise, l.outOfScope,
			c.emitted, c.bytes, c.tokens, c.wrong, c.noise, c.outOfScope)
	}

	// The behavioral assertion that fails on the legacy brief and passes on the
	// candidate: the brief must not hand a checkout another branch's opposing
	// decision when its own branch has a matching fact. Legacy ordering violates
	// it; the candidate must not.
	lb, cb := totals["brief"][0], totals["brief"][1]
	if lb.outOfScope == 0 {
		t.Errorf("legacy brief returned no out-of-scope facts; the demonstrated defect is not reproduced")
	}
	// A recording branch is provenance, not applicability, so other-branch
	// stamps are not blanket-forbidden. The labeled conflict is the release-1
	// Orchid decision on the main checkout. The candidate may keep that distinct
	// opposing rule beside main's own decision provided each emitted fact carries
	// its own recording branch and original session anchor on the wire, so the
	// consumer can interpret both in scope. Compare exact IDs, stamps and anchors.
	if !mqEmits(s.fx, legacy["orchid-main/brief"].em, "orchid.rel7") {
		t.Errorf("legacy orchid-main brief did not emit the opposing orchid.rel7: %v", legacy["orchid-main/brief"].res.EmittedKeys)
	}
	orchidBrief := cand["orchid-main/brief"].em
	if len(orchidBrief.IDs) > mqBriefLimit {
		t.Errorf("candidate orchid-main brief emitted %d facts, limit %d", len(orchidBrief.IDs), mqBriefLimit)
	}
	for _, c := range []struct{ key, branch string }{{"orchid.main14", "main"}, {"orchid.rel7", "release-1"}} {
		if c.key == "orchid.rel7" && !mqEmits(s.fx, orchidBrief, c.key) {
			continue // omission is also acceptable; the in-scope decision is what must stay
		}
		id := s.fx.idByKey[c.key]
		if !mqEmits(s.fx, orchidBrief, c.key) {
			t.Errorf("candidate orchid-main brief lost %s: %v", c.key, cand["orchid-main/brief"].res.EmittedKeys)
			continue
		}
		if got := orchidBrief.Branches[id]; got != c.branch || stored[id].Branch != c.branch {
			t.Errorf("%s wire branch %q, stored %q, want %q", c.key, got, stored[id].Branch, c.branch)
		}
		anchored := false
		for _, sess := range orchidBrief.Sessions[id] {
			if sess == mqSessionBase+c.key {
				anchored = true
			}
		}
		if !anchored {
			t.Errorf("%s emitted without its original session anchor: %v", c.key, orchidBrief.Sessions[id])
		}
	}
	d := mqConsume(mqConsumerInput{Request: taskByID["orchid-main"].Request, Branch: "main", Packet: orchidBrief.Stdout})
	if d.Choice != taskByID["orchid-main"].Choice || d.Cite != s.fx.idByKey["orchid.main14"] {
		t.Errorf("main-checkout consumer chose %q citing %q, want %q citing %s", d.Choice, d.Cite, taskByID["orchid-main"].Choice, s.fx.idByKey["orchid.main14"])
	}
	if cb.outOfScope > lb.outOfScope {
		t.Errorf("brief other-branch returns rose: legacy %d, candidate %d", lb.outOfScope, cb.outOfScope)
	}
	if cb.wrong >= lb.wrong {
		t.Errorf("brief wrong/stale returns did not fall: legacy %d, candidate %d", lb.wrong, cb.wrong)
	}
	// Surfaces that are repository-wide by contract keep their scope.
	if rb := totals["recall-branch"][1]; rb.outOfScope != 0 {
		t.Errorf("recall --branch emitted %d facts stamped with another branch", rb.outOfScope)
	}

	// Default recall still finds legitimate cross-branch knowledge: the opposing
	// release-1 Orchid decision is reachable from a main-checkout request.
	if !mqEmits(s.fx, cand["orchid-main/recall"].em, "orchid.rel7") {
		t.Errorf("default recall lost the cross-branch Orchid decision: %v", cand["orchid-main/recall"].res.EmittedKeys)
	}
	if !mqEmits(s.fx, cand["orchid-main/recall"].em, "orchid.main14") {
		t.Errorf("default recall lost the in-branch Orchid decision: %v", cand["orchid-main/recall"].res.EmittedKeys)
	}

	// A checkout whose branch never recorded the topic still gets the
	// repository's knowledge of it from brief.
	var fallback mqEmission
	mqWithConfig(true, func() {
		fallback = mqBrief(t, s.opts("release-1"), taskByID["sable-main"].Request)
	})
	if !mqEmits(s.fx, fallback, "sable.perm") {
		t.Errorf("brief from release-1 lost the repository-wide Sable permission: %v", keysOf(s.fx, fallback.IDs))
	}

	// A decision and its same-branch authored exception survive together on both
	// surfaces, and the rare permission keeps its prerequisite.
	for _, surface := range []string{"recall", "brief"} {
		q := cand["quill-release/"+surface].em
		if !mqEmits(s.fx, q, "quill.window") || !mqEmits(s.fx, q, "quill.exception") {
			t.Errorf("quill/%s dropped the decision or its exception: %v", surface, keysOf(s.fx, q.IDs))
		}
	}

	// Source records are untouched by either configuration.
	after, err := factstore.Load(s.brainDir)
	if err != nil {
		t.Fatalf("reload facts: %v", err)
	}
	if len(after) != submitted {
		t.Fatalf("store holds %d records after replay, submitted %d", len(after), submitted)
	}
	for _, r := range after {
		if before, ok := stored[r.ID]; !ok || before.Status != r.Status || before.Text != r.Text || before.Branch != r.Branch {
			t.Errorf("record %s changed during replay", r.ID)
		}
	}
	t.Log("reproduce: GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v -run '^TestMemoryQualityConsumerReplay$' ./internal/cli")
}

func mqEmits(fx *mqFixture, em mqEmission, key string) bool {
	for _, id := range em.IDs {
		if fx.keyByID[id] == key {
			return true
		}
	}
	return false
}
