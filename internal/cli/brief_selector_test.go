package cli

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
)

func selFact(text, path, branch, origin string, age int) factRecord {
	paths := normalizeFactPaths([]string{path})
	ts := time.Date(2026, 6, 5, 12, 0, 0, 0, time.UTC).AddDate(0, 0, -age)
	return factRecord{
		ID: factRecordID(text, paths), Paths: paths, Kind: factKindConvention, Text: text,
		Branch: branch, Origin: origin, Status: factStatusActive, CreatedAt: ts, UpdatedAt: ts,
	}
}

func selIDs(facts []factRecord) map[string]bool {
	out := map[string]bool{}
	for _, f := range facts {
		out[f.ID] = true
	}
	return out
}

// Two authored rules that apply on every branch must both survive even when
// they were recorded on another branch and share wording and taxonomy.
func TestBriefSelectorKeepsCrossBranchAuthoredRules(t *testing.T) {
	review := selFact("Publishing a release requires reviewer approval before the tag is pushed.", "workflow.release.publish", "main", factstore.OriginAuthored, 20)
	legal := selFact("Publishing a release also requires legal clearance before the tag is pushed.", "workflow.release.publish", "main", factstore.OriginAuthored, 21)
	got := rankBriefFacts([]factRecord{review, legal}, "publishing a release tag requires approval clearance", 3, "feature", nil)
	ids := selIDs(got)
	if !ids[review.ID] || !ids[legal.ID] {
		t.Fatalf("both authored rules must survive on a feature checkout, got %d facts: %v", len(got), ids)
	}
}

// Differently phrased retention rules from other branches stay attributable.
func TestBriefSelectorKeepsBranchProvenanceOnWire(t *testing.T) {
	main := selFact("Audit logs are retained for 14 days.", "policy.audit.retention", "main", factstore.OriginAuthored, 10)
	got := rankBriefFacts([]factRecord{main}, "audit logs retained days", 3, "feature", nil)
	if len(got) != 1 {
		t.Fatalf("other-branch rule must not be suppressed, got %d", len(got))
	}
	report := brainBriefJSONProjection(brainBriefReport{Facts: got})
	raw, err := json.Marshal(report.Facts)
	if err != nil {
		t.Fatal(err)
	}
	var wire []map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil || len(wire) != 1 || wire[0]["branch"] != "main" || wire[0]["id"] != main.ID {
		t.Fatalf("wire fact must carry id and recording branch: %s (%v)", raw, err)
	}
}

// A curator permission and a staff-badge rule from the same broad taxonomy are
// not evidence that an independent distilled override is redundant.
func TestBriefSelectorProtectsIndependentDistilledOverride(t *testing.T) {
	const path = "constraints.sprinkler.zones"
	override := selFact("Sprinkler zone four override stays active during the frost alert.", path, "feature", factstore.OriginDistilled, 5)
	rule := selFact("Sprinkler zone schedules need the grounds lead sign off.", path, "feature", factstore.OriginAuthored, 6)
	curator := selFact("Curators may adjust sprinkler timers in the rose garden.", path, "feature", factstore.OriginAuthored, 7)
	badge := selFact("Staff badge is required to open the sprinkler panel.", path, "feature", factstore.OriginAuthored, 8)
	got := rankBriefFacts([]factRecord{override, rule, curator, badge}, "sprinkler override frost alert schedules sign off", 2, "feature", nil)
	if !selIDs(got)[override.ID] {
		t.Fatalf("independent distilled override was displaced: %v", got)
	}
}

// A distilled restatement of an authored fact is positive evidence and may yield
// its slot to the authored companion.
func TestBriefSelectorDisplacesProvenRestatement(t *testing.T) {
	const path = "constraints.fable.permissions"
	perm := selFact("Auditors may export the Fable ledger while an incident ticket is open.", path, "feature", factstore.OriginAuthored, 25)
	approval := selFact("Exporting the Fable ledger requires reviewer approval before the download starts.", path, "feature", factstore.OriginAuthored, 25)
	para := selFact("Auditors may export the Fable ledger while an incident ticket is open today.", path, "feature", factstore.OriginDistilled, 30)
	got := rankBriefFacts([]factRecord{perm, para, approval}, "auditors export Fable ledger incident ticket", 2, "feature", nil)
	ids := selIDs(got)
	if !ids[perm.ID] || !ids[approval.ID] {
		t.Fatalf("permission and its approval must both be kept, got %v", got)
	}
}
