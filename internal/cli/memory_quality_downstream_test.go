//go:build brain_harness

package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

// Memory-quality repeat ingestion, reversibility and downstream choices
// (milestone 3). Synthetic data, temporary stores, shipped root command with
// real argv. Consumer choices are deterministic rule checks, not model results.
//
//	GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v \
//	    -run '^(TestMemoryQualityRepeatIngestion|TestMemoryQualityDownstreamChoices)$' ./internal/cli

func mqLoadByID(t *testing.T, brainDir string) (map[string]factRecord, []factRecord) {
	t.Helper()
	loaded, err := factstore.Load(brainDir)
	if err != nil {
		t.Fatalf("load facts: %v", err)
	}
	byID := map[string]factRecord{}
	for _, r := range loaded {
		byID[r.ID] = r
	}
	return byID, loaded
}

func mqActiveByBranch(recs []factRecord) map[string]int {
	out := map[string]int{}
	for _, r := range recs {
		if r.Status == factStatusActive {
			out[r.Branch]++
		}
	}
	return out
}

// mqRemember re-ingests one fixture record through the shipped `remember`
// command, from a checkout on the record's own branch and citing its original
// session.
func mqRemember(t *testing.T, s *mqStore, spec mqSpec) {
	t.Helper()
	mqRun(t, s.opts(spec.branch), "remember", spec.text,
		"--path", spec.path, "--agent", "none", "--session", mqSessionBase+spec.key)
}

func mqDuplicateIDs(ids []string) []string {
	seen := map[string]bool{}
	var dup []string
	for _, id := range ids {
		if seen[id] {
			dup = append(dup, id)
		}
		seen[id] = true
	}
	return dup
}

func TestMemoryQualityRepeatIngestion(t *testing.T) {
	s := mqSetupStore(t)
	fx := s.fx
	origByID, orig := mqLoadByID(t, s.brainDir)
	origActive := mqActiveByBranch(orig)

	var specs []mqSpec
	for _, sp := range mqTargeted {
		if sp.authored && sp.status == "" {
			specs = append(specs, sp)
		}
	}
	if len(specs) < 8 {
		t.Fatalf("expected a meaningful authored set to re-ingest, got %d", len(specs))
	}

	var before map[string]mqCell
	mqWithConfig(true, func() { before = mqMeasureAll(t, s) })

	// First pass: re-ingest the same synthetic inputs.
	for _, sp := range specs {
		mqRemember(t, s, sp)
	}
	pass1ByID, pass1 := mqLoadByID(t, s.brainDir)
	if len(pass1) != len(orig) {
		t.Fatalf("re-ingestion changed the record count %d -> %d", len(orig), len(pass1))
	}
	if got := mqActiveByBranch(pass1); !reflect.DeepEqual(got, origActive) {
		t.Fatalf("active counts changed: %v -> %v", origActive, got)
	}
	for _, sp := range specs {
		id := fx.idByKey[sp.key]
		o, a := origByID[id], pass1ByID[id]
		if a.ID != id || a.Text != o.Text || a.Branch != o.Branch || a.Origin != o.Origin || a.Status != o.Status || !a.CreatedAt.Equal(o.CreatedAt) {
			t.Errorf("%s: identity or metadata changed:\nbefore %+v\nafter  %+v", sp.key, o, a)
		}
		anchored := false
		for _, an := range a.Provenance {
			if an.SessionID == mqSessionBase+sp.key && an.Commit == "c-"+sp.key {
				anchored = true
			}
		}
		if !anchored {
			t.Errorf("%s: original evidence anchor lost: %+v", sp.key, a.Provenance)
		}
	}

	// Second pass: repeating again must be a no-op on the store.
	for _, sp := range specs {
		mqRemember(t, s, sp)
	}
	_, pass2 := mqLoadByID(t, s.brainDir)
	if !reflect.DeepEqual(pass1, pass2) {
		t.Errorf("a repeated re-ingestion changed the store (not idempotent)")
	}

	// Returned copies are not multiplied on any surface.
	var after map[string]mqCell
	mqWithConfig(true, func() { after = mqMeasureAll(t, s) })
	for key, b := range before {
		a := after[key]
		if d := mqDuplicateIDs(a.em.IDs); len(d) > 0 {
			t.Errorf("%s: duplicate fact IDs emitted: %v", key, d)
		}
		if a.res.EmittedFacts > b.res.EmittedFacts {
			t.Errorf("%s: emitted facts grew %d -> %d after re-ingestion", key, b.res.EmittedFacts, a.res.EmittedFacts)
		}
		if a.res.CriticalRecall < b.res.CriticalRecall {
			t.Errorf("%s: critical recall fell %.2f -> %.2f", key, b.res.CriticalRecall, a.res.CriticalRecall)
		}
	}
	t.Logf("re-ingested %d authored records twice: records=%d active_by_branch=%v (unchanged)", len(specs), len(pass2), origActive)

	// ---- Supersession is inspectable and reversible in the temporary store.
	heronReq := mqFrozenTasks[4].Request
	oldID, newID := fx.idByKey["heron.old"], fx.idByKey["heron.new"]
	oldBefore := pass2ByID(pass2)[oldID]
	if oldBefore.Status != factStatusSuperseded || oldBefore.SupersededBy != newID {
		t.Fatalf("fixture precondition: heron.old should be superseded by heron.new: %+v", oldBefore)
	}

	var normal mqEmission
	mqWithConfig(true, func() { normal = mqRecall(t, s.opts("feature"), heronReq, "feature") })
	if !mqEmits(fx, normal, "heron.new") || mqEmits(fx, normal, "heron.old") {
		t.Errorf("normal retrieval must support the current choice only: %v", keysOf(fx, normal.IDs))
	}
	if d := mqConsume(mqConsumerInput{Request: heronReq, Branch: "feature", Packet: normal.Stdout}); d.Choice != "no-deploys-are-automatic" || d.Cite != newID {
		t.Errorf("normal retrieval did not yield the current choice: %+v", d)
	}

	// Historical inspection: recall --all exposes the original ID and lineage.
	histOut := mqRun(t, s.opts("feature"), "recall", heronReq, "--all", "--branch", "feature", "--k", "10", "--json")
	var hist struct {
		Facts []factRecord `json:"facts"`
	}
	if err := json.Unmarshal([]byte(histOut), &hist); err != nil {
		t.Fatalf("decode --all recall: %v\n%s", err, histOut)
	}
	foundOld := false
	for _, f := range hist.Facts {
		if f.ID == oldID {
			foundOld = true
			if f.Status != factStatusSuperseded || f.SupersededBy != newID || f.Text != oldBefore.Text {
				t.Errorf("historical inspection lost lineage: %+v", f)
			}
		}
	}
	if !foundOld {
		t.Fatalf("recall --all did not expose the superseded original %s", oldID)
	}

	// Explicit restoration: re-authoring the original statement revives it.
	heronNewBefore := pass2ByID(pass2)[newID]
	mqRemember(t, s, mqSpecByKey(t, "heron.old"))
	restByID, rest := mqLoadByID(t, s.brainDir)
	got := restByID[oldID]
	if len(rest) != len(pass2) {
		t.Errorf("restoration changed the record count %d -> %d", len(pass2), len(rest))
	}
	if got.Status != factStatusActive || got.SupersededBy != "" {
		t.Errorf("restoration did not reactivate the original: %+v", got)
	}
	if got.ID != oldID || got.Text != oldBefore.Text || !got.CreatedAt.Equal(oldBefore.CreatedAt) {
		t.Errorf("restoration replaced the original instead of reviving it: %+v", got)
	}
	kept := false
	for _, an := range got.Provenance {
		if an.SessionID == mqSessionBase+"heron.old" && an.Commit == "c-heron.old" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("restoration dropped the original evidence anchor: %+v", got.Provenance)
	}
	if !reflect.DeepEqual(restByID[newID], heronNewBefore) {
		t.Errorf("restoring the original modified the replacement record")
	}
	wantActive := mqActiveByBranch(pass2)
	wantActive["feature"]++
	if got := mqActiveByBranch(rest); !reflect.DeepEqual(got, wantActive) {
		t.Errorf("active counts after restoration = %v, want %v", got, wantActive)
	}
	var restored mqEmission
	mqWithConfig(true, func() { restored = mqRecall(t, s.opts("feature"), heronReq, "feature") })
	if !mqEmits(fx, restored, "heron.old") {
		t.Errorf("restored original is not retrievable again: %v", keysOf(fx, restored.IDs))
	}
	t.Logf("supersession: heron.old=%s superseded_by=%s; --all exposes lineage; remember restores it (active feature %d -> %d)",
		oldID, newID, mqActiveByBranch(pass2)["feature"], mqActiveByBranch(rest)["feature"])
	t.Log("reproduce: GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v -run '^TestMemoryQualityRepeatIngestion$' ./internal/cli")
	_ = orig
}

func pass2ByID(recs []factRecord) map[string]factRecord {
	m := map[string]factRecord{}
	for _, r := range recs {
		m[r.ID] = r
	}
	return m
}

func mqSpecByKey(t *testing.T, key string) mqSpec {
	t.Helper()
	for _, sp := range mqTargeted {
		if sp.key == key {
			return sp
		}
	}
	t.Fatalf("unknown fixture key %s", key)
	return mqSpec{}
}

// mqDecisionCorrect scores one consumer decision against the labeled task. The
// choice must match; a non-abstention must cite an accepted source that
// resolves to an original stored record on the checkout's branch.
func mqDecisionCorrect(fx *mqFixture, stored map[string]factRecord, task mqTask, d mqConsumerDecision) (bool, string) {
	if d.Choice != task.Choice {
		return false, "choice " + d.Choice + " != " + task.Choice
	}
	if task.Choice == "abstain" {
		if d.Cite != "" {
			return false, "abstention carried a citation"
		}
		return true, ""
	}
	rec, ok := stored[d.Cite]
	if !ok {
		return false, "citation " + d.Cite + " does not resolve to a stored record"
	}
	key := fx.keyByID[d.Cite]
	accepted := false
	for _, g := range task.Critical {
		for _, m := range g {
			if m == key {
				accepted = true
			}
		}
	}
	if !accepted {
		return false, "cited " + key + " is not an accepted source"
	}
	if rec.Branch != task.Branch {
		return false, "cited " + key + " is stamped " + rec.Branch
	}
	resolved := false
	for _, an := range rec.Provenance {
		if an.SessionID == mqSessionBase+key {
			resolved = true
		}
	}
	if !resolved {
		return false, "cited " + key + " has no original source anchor"
	}
	return true, ""
}

func TestMemoryQualityDownstreamChoices(t *testing.T) {
	// The consumer must not be able to read the answer key.
	src, err := os.ReadFile("memory_quality_consumer_test.go")
	if err != nil {
		t.Fatalf("read consumer source: %v", err)
	}
	for _, banned := range []string{"mqFrozenTasks", "mqTask", "mqFixture", "idByKey", "keyByID", "mqTargeted", "Critical", "factstore", "factRecord"} {
		if strings.Contains(string(src), banned) {
			t.Errorf("consumer source references %q; it may only see the task and the emitted packet", banned)
		}
	}

	s := mqSetupStore(t)
	fx := s.fx
	stored, _ := mqLoadByID(t, s.brainDir)

	var legacy, cand map[string]mqCell
	mqWithConfig(false, func() { legacy = mqMeasureAll(t, s) })
	mqWithConfig(true, func() { cand = mqMeasureAll(t, s) })

	type tally struct{ legacyOK, candOK, total int }
	bySurface := map[string]*tally{}
	for _, surface := range mqSurfaces {
		bySurface[surface] = &tally{}
	}
	for _, task := range mqFrozenTasks {
		for _, surface := range mqSurfaces {
			key := task.ID + "/" + surface
			ld := mqConsume(mqConsumerInput{Request: task.Request, Branch: task.Branch, Packet: legacy[key].em.Stdout})
			cd := mqConsume(mqConsumerInput{Request: task.Request, Branch: task.Branch, Packet: cand[key].em.Stdout})
			lok, lwhy := mqDecisionCorrect(fx, stored, task, ld)
			cok, cwhy := mqDecisionCorrect(fx, stored, task, cd)
			tl := bySurface[surface]
			tl.total++
			if lok {
				tl.legacyOK++
			}
			if cok {
				tl.candOK++
			}
			t.Logf("%-16s %-13s want=%-38s legacy=%-38s ok=%-5v candidate=%-38s ok=%-5v tokens legacy~%d candidate~%d",
				task.ID, surface, task.Choice, ld.Choice, lok, cd.Choice, cok, legacy[key].res.TokenEstimate, cand[key].res.TokenEstimate)
			if lok && !cok {
				t.Errorf("%s: candidate lost a previously correct choice: %s", key, cwhy)
			}
			if !cok {
				t.Errorf("%s: candidate choice is wrong: %s (%+v) packet keys %v", key, cwhy, cd, cand[key].res.EmittedKeys)
			}
			if !lok {
				t.Logf("%s: legacy choice wrong: %s", key, lwhy)
			}
			// The emitted packet must itself carry the cited fact's anchor; store resolution alone is not evidence.
			if cok && task.Choice != "abstain" {
				anchored := false
				for _, s := range cand[key].em.Sessions[cd.Cite] {
					if s == mqSessionBase+fx.keyByID[cd.Cite] {
						anchored = true
					}
				}
				if !anchored {
					t.Errorf("%s: emitted packet carries no source anchor for cited fact %s", key, cd.Cite)
				}
			}
		}
	}
	for _, surface := range mqSurfaces {
		tl := bySurface[surface]
		t.Logf("surface=%-13s deterministic task checks: legacy correct %d/%d, candidate correct %d/%d (consumer is rule-based, not a model)",
			surface, tl.legacyOK, tl.total, tl.candOK, tl.total)
		if tl.candOK != tl.total {
			t.Errorf("surface %s: candidate correct %d/%d", surface, tl.candOK, tl.total)
		}
	}

	// Equivalent phrasing earns the action; an ID or key string alone does not.
	oldID := fx.idByKey["orchid.main14"]
	packet := func(facts ...map[string]string) string {
		b, _ := json.Marshal(map[string]any{"facts": facts})
		return string(b)
	}
	f := func(id, branch, text string) map[string]string {
		return map[string]string{"id": id, "branch": branch, "text": text}
	}
	orchidReq := mqFrozenTasks[0].Request
	fableReq := mqFrozenTasks[2].Request
	quillReq := mqFrozenTasks[3].Request
	for _, c := range []struct {
		name, request, branch, packet, want string
	}{
		{"paraphrase weeks", orchidReq, "main", packet(f("p1", "main", "Orchid cache items stay around for two weeks on main.")), "ttl-14-days"},
		{"paraphrase fortnight", orchidReq, "main", packet(f("p1", "main", "On main the Orchid cache keeps entries for a fortnight before expiry.")), "ttl-14-days"},
		{"answer-key id with contrary text", orchidReq, "main", packet(f(oldID, "main", "Orchid cache entries expire after 30 days on main.")), "ttl-30-days"},
		{"answer-key id, off-topic text", orchidReq, "main", packet(f(oldID, "main", "Inventory entry 001 lists blue ribbons.")), "abstain"},
		{"other branch only", orchidReq, "main", packet(f("p1", "release-1", "Orchid cache entries expire after 7 days on release-1.")), "abstain"},
		{"empty packet", orchidReq, "main", packet(), "abstain"},
		{"unseen permission paraphrase", fableReq, "feature", packet(
			f("p1", "feature", "Auditors are permitted to download the Fable ledger once an incident is open."),
			f("p2", "feature", "Fable ledger exports need reviewer approval first.")), "allow-after-reviewer-approval"},
		{"permission without its prerequisite", fableReq, "feature", packet(
			f("p1", "feature", "Auditors may export the Fable ledger while an incident ticket is open.")), "allow"},
		{"permission denied on branch", fableReq, "main", packet(f("p1", "main", "Fable ledger export is disabled on main.")), "deny"},
		{"decision with its exception", quillReq, "release-1", packet(
			f("p1", "release-1", "Quill migrations run only inside the Tuesday window on release-1."),
			f("p2", "release-1", "Quill migrations on release-1 may run outside the Tuesday window for security fixes.")), "outside-window-only-for-security-fixes"},
		{"decision without its exception", quillReq, "release-1", packet(
			f("p1", "release-1", "Quill migrations run only inside the Tuesday window on release-1.")), "inside-window-only"},
	} {
		got := mqConsume(mqConsumerInput{Request: c.request, Branch: c.branch, Packet: c.packet})
		if got.Choice != c.want {
			t.Errorf("%s: choice = %q, want %q (%s)", c.name, got.Choice, c.want, got.Why)
		}
	}
	t.Log("reproduce: GOMAXPROCS=1 go test -p=1 -parallel=1 -tags brain_harness -count=1 -v -run '^TestMemoryQualityDownstreamChoices$' ./internal/cli")
}
