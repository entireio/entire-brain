package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/entireio/entire-brain/internal/cli/internal/retrieval"
)

func factIndexTestEquivalent(t *testing.T, env base.EntireEnv, scope string, source, candidates []factRecord, query string, limit int, includeAll bool) []factRecord {
	t.Helper()
	beforeSource, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	beforeCandidates, err := json.Marshal(candidates)
	if err != nil {
		t.Fatal(err)
	}
	want := rankFactsAt(candidates, query, limit, includeAll, factIndexTestClock())
	got, err := rankFactsIndexedAt(context.Background(), env, scope, source, candidates, query, limit, includeAll, factIndexTestClock())
	if err != nil {
		t.Fatalf("indexed query %q: %v", query, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("indexed query=%q limit=%d all=%v\n got=%+v\nwant=%+v", query, limit, includeAll, got, want)
	}
	afterSource, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	afterCandidates, err := json.Marshal(candidates)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeSource) != string(afterSource) || string(beforeCandidates) != string(afterCandidates) {
		t.Fatal("index preparation or ranking mutated caller-owned records")
	}
	return got
}

func TestFactIndexMatchesScannerAcrossQueriesAndFilters(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	source := factIndexTestCorpus()
	queries := []string{
		"checkpoint retry", "retry retry checkpoint", "MySQL HTTPParser", "facts_query.go cache",
		"café Привет", "東京大学 数据库 검색정책", "architecture index", "absentzzzz", "how does the", "", " \t ",
		"checkpoint " + strings.Repeat("absentzzzz ", 300),
	}
	selections := []struct {
		name  string
		facts []factRecord
	}{
		{"whole", source},
		{"taxonomy", filterFacts(source, "architecture.index", "", time.Time{})},
		{"kind", filterFacts(source, "", "gotcha", time.Time{})},
		{"since", filterFacts(source, "", "", factIndexTestClock().Add(-12*time.Hour))},
		{"empty", []factRecord{}},
	}
	for _, selected := range selections {
		for _, query := range queries {
			for _, includeAll := range []bool{false, true} {
				for _, limit := range []int{0, 1, 9, 200} {
					factIndexTestEquivalent(t, env, "mixed-source", source, selected.facts, query, limit, includeAll)
				}
			}
		}
	}
}

func TestFactIndexFilteredStatisticsExcludeUnselectedCorpus(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	var selected []factRecord
	for i := range 9 {
		selected = append(selected, factIndexTestRecord(fmt.Sprintf("apple-%d", i), "apple"))
	}
	selected = append(selected, factIndexTestRecord("rare-banana", "banana"))
	source := append([]factRecord(nil), selected...)
	for i := range 100 {
		r := factIndexTestRecord(fmt.Sprintf("unselected-%d", i), "banana")
		r.Kind = "gotcha"
		source = append(source, r)
	}
	got := factIndexTestEquivalent(t, env, "filtered-idf", source, selected, "apple banana", 10, false)
	if len(got) == 0 || got[0].ID != "rare-banana" {
		t.Fatalf("filtered rare term did not win: %v", factIDs(got))
	}
}

func TestFactIndexPreservesDuplicateCandidatesAndSameIDPayloads(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	a := factIndexTestRecord("same-id", "apple checkpoint")
	b := factIndexTestRecord("same-id", "banana session")
	b.Author, b.Provenance = "other-author", []factAnchor{{SessionID: "foreign:other"}}
	c := factIndexTestRecord("nonmatch", "unrelated words")
	// Duplicate source signatures and duplicate selected candidates are legal
	// inputs to the ranker even though a canonical store normally keys by ID.
	source := []factRecord{a, a, b, c}
	selected := []factRecord{a, b, a, c}
	for _, query := range []string{"apple banana", "apple", "banana", ""} {
		for _, all := range []bool{false, true} {
			factIndexTestEquivalent(t, env, "duplicate-records", source, selected, query, 20, all)
		}
	}
}

func TestFactIndexKeepsStableTiesAndRelatedFamilyOrdering(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	a := factIndexTestRecord("family-a", "checkpoint retry")
	b := factIndexTestRecord("family-b", "checkpoint retry")
	c := factIndexTestRecord("family-c", "checkpoint retry")
	d := factIndexTestRecord("independent", "checkpoint retry")
	a.RelatedIDs = []string{b.ID}
	b.RelatedIDs = []string{c.ID}
	source := []factRecord{a, b, c, d}
	for _, query := range []string{"checkpoint", ""} {
		for _, all := range []bool{false, true} {
			for _, k := range []int{1, 2, 3, 4} {
				factIndexTestEquivalent(t, env, "families", source, source, query, k, all)
			}
		}
	}
	got := factIndexTestEquivalent(t, env, "families", source, source, "checkpoint", 4, false)
	if want := []string{a.ID, c.ID, d.ID, b.ID}; !reflect.DeepEqual(factIDs(got), want) {
		t.Fatalf("greedy one-sided chain demotion changed: got %v want %v", factIDs(got), want)
	}
}

func TestFactIndexUsesCurrentPayloadWhenSourceSignatureDoesNotContainCandidate(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	old := factIndexTestRecord("same-id", "old alpha record")
	source := []factRecord{old}
	factIndexTestEquivalent(t, env, "fresh-payload", source, source, "alpha", 10, false)
	current := old
	current.Text, current.Author = "new omega record", "fresh-author"
	current.Provenance = []factAnchor{{SessionID: "new-session", Transcript: "sessions/current.jsonl"}}
	got := factIndexTestEquivalent(t, env, "fresh-payload", source, []factRecord{current}, "omega", 10, false)
	if len(got) != 1 || got[0].Text != current.Text || got[0].Author != current.Author {
		t.Fatalf("cache substituted stale payload: %+v", got)
	}
}

func TestFactIndexTracksRecordLifecycleAndMetadataChanges(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	initial := []factRecord{factIndexTestRecord("one", "alpha retry"), factIndexTestRecord("two", "banana session")}
	changes := []struct {
		name   string
		change func([]factRecord) []factRecord
		query  string
	}{
		{"same-size-text", func(r []factRecord) []factRecord { r[0].Text = "omega retry"; return r }, "omega"},
		{"insert", func(r []factRecord) []factRecord { return append(r, factIndexTestRecord("three", "omega checkpoint")) }, "omega"},
		{"retract", func(r []factRecord) []factRecord { r[0].Status = factmerge.StatusRetracted; return r }, "alpha"},
		{"delete", func(r []factRecord) []factRecord { return r[1:] }, "alpha"},
		{"paths", func(r []factRecord) []factRecord { r[0].Paths = []string{"constraints.session.omega"}; return r }, "omega"},
		{"stored-locus", func(r []factRecord) []factRecord { r[0].Locus = []string{"facts_query.go"}; return r }, "retry facts_query.go"},
		{"provenance-author", func(r []factRecord) []factRecord {
			r[0].Author = "updated-author"
			r[0].Provenance = []factAnchor{{SessionID: "legacy:changed", Commit: "public-anchor"}}
			return r
		}, "alpha"},
		{"branch-recency", func(r []factRecord) []factRecord {
			r[0].Branch = "other"
			r[0].UpdatedAt = factIndexTestClock()
			return r
		}, "alpha banana"},
	}
	for _, change := range changes {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			scope := "lifecycle-" + change.name
			factIndexTestEquivalent(t, env, scope, initial, initial, "alpha banana", 10, false)
			current := change.change(factIndexTestClone(t, initial))
			factIndexTestEquivalent(t, env, scope, current, current, change.query, 10, false)
			factIndexTestEquivalent(t, env, scope, current, current, change.query, 10, true)
		})
	}
}

func TestFactIndexMatchesCurrentGlobalFallback(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	local := factIndexTestRecord("shared", "checkpoint retry")
	global := local
	global.Branch, global.Author, global.Origin = "", "global-author", "imported"
	global.Provenance = []factAnchor{{SessionID: "mem0:public-global"}}
	for _, status := range []string{factmerge.StatusActive, factmerge.StatusRetracted, factmerge.StatusSuperseded} {
		local.Status = status
		merged, ids := retrieval.MergeGlobalFacts([]factRecord{local}, []factRecord{global})
		got := factIndexTestEquivalent(t, env, "global-fallback", append([]factRecord{local}, global), merged, "checkpoint", 10, false)
		if len(got) != 1 {
			t.Fatalf("global fallback produced %d results", len(got))
		}
		if status == factmerge.StatusActive && ids[got[0].ID] {
			t.Fatal("live local copy lost source precedence")
		}
		if status != factmerge.StatusActive && (!ids[got[0].ID] || got[0].Author != global.Author) {
			t.Fatal("inactive local copy suppressed current global payload")
		}
	}
}

func TestFactIndexCancellationNeverBecomesSuccessfulFallback(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	source := factIndexTestCorpus()
	for _, warm := range []bool{false, true} {
		if warm {
			factIndexTestEquivalent(t, env, "cancel", source, source, "checkpoint", 10, false)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := rankFactsIndexedAt(ctx, env, "cancel", source, source, "checkpoint", 10, false, factIndexTestClock())
		if !errors.Is(err, context.Canceled) || len(got) != 0 {
			t.Fatalf("warm=%v cancellation became success/fallback: %+v, %v", warm, got, err)
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancel()
	if _, err := rankFactsIndexedAt(ctx, env, "cancel", source, source, "checkpoint", 10, false, factIndexTestClock()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline identity changed: %v", err)
	}
}

func TestFactIndexOptionalCacheFailuresRetainScanner(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"root-is-file", "root-is-symlink", "read-only-root"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			env := factIndexTestEnv(t)
			source := factIndexTestCorpus()
			switch kind {
			case "root-is-file":
				env.PluginCacheDir = filepath.Join(t.TempDir(), "cache-file")
				if err := os.WriteFile(env.PluginCacheDir, []byte("sentinel"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "root-is-symlink":
				outside := t.TempDir()
				env.PluginCacheDir = filepath.Join(t.TempDir(), "cache-link")
				if err := os.Symlink(outside, env.PluginCacheDir); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				t.Cleanup(func() {
					entries, err := os.ReadDir(outside)
					if err != nil || len(entries) != 0 {
						t.Errorf("unsafe cache root wrote outside: %v (%v)", entries, err)
					}
				})
			case "read-only-root":
				if err := os.Chmod(env.PluginCacheDir, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(env.PluginCacheDir, 0o700) })
				probe := filepath.Join(env.PluginCacheDir, "permission-probe")
				if err := os.WriteFile(probe, []byte("x"), 0o600); err == nil {
					_ = os.Remove(probe)
					t.Skip("host does not enforce read-only directory permissions")
				} else if !errors.Is(err, os.ErrPermission) {
					t.Fatalf("unexpected permission precondition: %v", err)
				}
			}
			factIndexTestEquivalent(t, env, kind, source, source, "checkpoint retry", 10, false)
		})
	}
}

func TestFactIndexConcurrentSourceRevisionsRemainEquivalent(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	baseFacts := factIndexTestCorpus()
	versions := [][]factRecord{baseFacts, factIndexTestClone(t, baseFacts), factIndexTestClone(t, baseFacts)}
	versions[1][1].Text = "unique revision-one checkpoint"
	versions[2][1].Text = "unique revision-two checkpoint"
	versions[2][2].Status = factmerge.StatusRetracted
	start := make(chan struct{})
	errorsFound := make(chan error, 24)
	var group sync.WaitGroup
	for worker := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			for pass := range 3 {
				source := versions[(worker+pass)%len(versions)]
				want := rankFactsAt(source, "checkpoint revision", 10, false, factIndexTestClock())
				got, err := rankFactsIndexedAt(context.Background(), env, "concurrent", source, source, "checkpoint revision", 10, false, factIndexTestClock())
				if err != nil || !reflect.DeepEqual(got, want) {
					errorsFound <- fmt.Errorf("worker=%d pass=%d mismatched current snapshot: %v", worker, pass, err)
				}
			}
		}()
	}
	close(start)
	group.Wait()
	close(errorsFound)
	for err := range errorsFound {
		t.Error(err)
	}
}

func TestFactIndexPreparedScoresExactlyMatchScanner(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	source := factIndexTestCorpus()
	// Exercise the prepared path directly: a high-level scanner fallback must
	// not make a broken or unused prepared scorer look equivalent.
	index, err := openFactPreparedIndex(context.Background(), env, "direct-scores", source)
	if err != nil {
		t.Fatal(err)
	}
	reordered := append([]factRecord(nil), source...)
	reordered[0], reordered[3] = reordered[3], reordered[0]
	duplicate := append([]factRecord(nil), source...)
	duplicate[0] = duplicate[3]
	selections := [][]factRecord{
		source, reordered, duplicate,
		filterFacts(source, "architecture.index", "", time.Time{}),
		filterFacts(source, "", "gotcha", time.Time{}),
		{source[1], source[2], source[1], source[4]},
	}
	for _, selected := range selections {
		for _, query := range []string{"checkpoint retry", "MySQL HTTPParser", "café Привет", "東京大学 数据库", "facts_query.go cache", "absentzzzz", "retry " + strings.Repeat("absentzzzz ", 100)} {
			terms, locus := factQueryTerms(query), base.FactLocus(query)
			got, err := prepareIndexedFactScores(context.Background(), index, source, selected, terms, locus)
			if err != nil {
				t.Fatalf("prepare query %q: %v", query, err)
			}
			want := prepareScannedFactScores(selected, terms, locus)
			for i, fact := range selected {
				if actual, expected := got(i, fact), want(i, fact); actual != expected {
					t.Fatalf("query=%q selected=%d row=%d exact score changed: %.17g != %.17g", query, len(selected), i, actual, expected)
				}
			}
		}
	}
}

func TestFactIndexFreshCanonicalRecordsObserveLegacyOnlyChanges(t *testing.T) {
	t.Parallel()
	env := factIndexTestEnv(t)
	brainDir := t.TempDir()
	original := factIndexTestRecord("canonical", "alpha checkpoint")
	if err := factstore.Write(brainDir, []factRecord{original}); err != nil {
		t.Fatal(err)
	}
	canonicalPath := filepath.Join(brainDir, factstore.RepositoryPath)
	before, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatal(err)
	}
	first, err := factstore.Load(brainDir)
	if err != nil {
		t.Fatal(err)
	}
	factIndexTestEquivalent(t, env, "legacy-writer", first, first, "checkpoint", 10, false)
	legacy := factIndexTestRecord("legacy", "omega checkpoint")
	legacy.Provenance = []factAnchor{{SessionID: "legacy:released-writer"}}
	legacyDir := filepath.Join(brainDir, "facts", "released-writer")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, factstore.FileName), append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(canonicalPath)
	if err != nil || string(before) != string(after) {
		t.Fatalf("legacy-only fixture changed canonical bytes: %v", err)
	}
	current, err := factstore.Load(brainDir)
	if err != nil {
		t.Fatal(err)
	}
	got := factIndexTestEquivalent(t, env, "legacy-writer", current, current, "omega", 10, false)
	if len(got) != 1 || got[0].ID != legacy.ID {
		t.Fatalf("new legacy source absent from current indexed ranking: %v", factIDs(got))
	}
}

func TestFactIndexCurrentMetadataAndIdentitySurvivePreparationReuse(t *testing.T) {
	t.Parallel()
	variants := []struct {
		name   string
		mutate func(*factRecord)
	}{
		{"author-provenance", func(f *factRecord) {
			f.Author = "current-author"
			f.Provenance = []factAnchor{{SessionID: "current-session", TurnID: "turn-2"}}
		}},
		{"identity", func(f *factRecord) { f.ID = "current-id" }},
		{"status", func(f *factRecord) { f.Status = factStatusRetracted }},
		{"kind", func(f *factRecord) { f.Kind = "gotcha" }},
		{"recency", func(f *factRecord) { f.UpdatedAt = factIndexTestClock().Add(time.Hour) }},
		{"related", func(f *factRecord) { f.RelatedIDs = []string{"two"} }},
		{"locus", func(f *factRecord) { f.Locus = []string{"fresh_scope.go"} }},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			env := factIndexTestEnv(t)
			source := []factRecord{factIndexTestRecord("one", "checkpoint retry facts_query.go"), factIndexTestRecord("two", "retry backoff")}
			if _, err := openFactPreparedIndex(context.Background(), env, v.name, source); err != nil {
				t.Fatal(err)
			}
			current := factIndexTestClone(t, source)
			v.mutate(&current[0])
			index, err := openFactPreparedIndex(context.Background(), env, v.name, current)
			if err != nil {
				t.Fatal(err)
			}
			if !index.reused {
				t.Fatal("metadata-only change rebuilt lexical preparation")
			}
			for _, query := range []string{"checkpoint retry", "facts_query.go", "fresh_scope.go retry", "retry"} {
				for _, all := range []bool{false, true} {
					factIndexTestEquivalent(t, env, v.name, current, current, query, 10, all)
				}
				terms, locus := factQueryTerms(query), base.FactLocus(query)
				indexed, err := prepareIndexedFactScores(context.Background(), index, current, current, terms, locus)
				if err != nil {
					t.Fatal(err)
				}
				scanned := prepareScannedFactScores(current, terms, locus)
				for i, fact := range current {
					if indexed(i, fact) != scanned(i, fact) {
						t.Fatal("cached preparation substituted stale metadata or locus")
					}
				}
			}
		})
	}
}
