package factstore

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
)

// The local policy contains no memory contents, IDs, or copies of private
// evidence. Selection is derived from the current snapshot so retract, GC,
// reclassification and new evidence cannot leave a stale secondary store.
const CurationPath = "facts/curation-budget"
const DefaultBudget = 96
const MaxBudget = 10000

func ReadBudget(brainDir string) (int, error) {
	data, ok, err := brainstore.ReadMemoryStateFile(brainDir, CurationPath, "memory curation budget", 64)
	if err != nil || !ok {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 1 || n > MaxBudget {
		return 0, fmt.Errorf("invalid memory curation budget; run memories curate --reset")
	}
	return n, nil
}

// Match entire, context-free activity reports only. In particular a test
// result followed by an explanation, exception or recovery step is evidence.
var activityOnly = regexp.MustCompile(`(?i)^(?:(?:(?:the )?(?:agent|assistant|user|developer|we|i) )?(?:reviewed (?:patch|pr|pull request) #[0-9]+|ran [0-9]+ tests?(?: successfully)?|(?:opened|viewed|read|edited|modified|created|updated) (?:the file )?[[:alnum:]_./-]+\.[a-z0-9]+)|(?:all )?[0-9]+ tests? (?:passed|ran successfully)|(?:build|ci run|test run|pipeline)(?: #[0-9]+)? (?:passed|succeeded|completed successfully)|(?:all )?(?:tests|checks|builds) (?:passed|are passing)|(?:working tree|worktree) (?:is )?clean)[.!]?$`)

func ActivityOnly(text string) bool {
	return activityOnly.MatchString(strings.Join(strings.Fields(text), " "))
}

type Collection struct {
	Budget   int            `json:"budget"`
	Stored   int            `json:"stored"`
	Active   int            `json:"active"`
	Pinned   int            `json:"pinned"`
	Selected int            `json:"selected_distilled"`
	Activity int            `json:"activity_only"`
	Deferred int            `json:"other_distilled"`
	Topics   map[string]int `json:"topics"`
}

type choice struct {
	index int
	topic string
	score int
	round int
}

var rationale = regexp.MustCompile(`(?i)\b(because|otherwise|instead of|due to|to avoid|unless|except|only if|requires?|must|never|cannot|do not|always|prefer)\b`)

// Independent sessions are stronger evidence than many lines in one turn.
// A one-off constraint or failed approach can still win over repeated trivia.
func priority(r factmerge.Record) int {
	weight := 0
	switch KindOrInferred(r) {
	case factmerge.KindInvariant, factmerge.KindClosedNegative:
		weight = 5
	case factmerge.KindPreference, factmerge.KindGotcha:
		weight = 4
	case factmerge.KindDecision:
		weight = 2
	}
	if rationale.MatchString(r.Text) {
		weight += 4
	}
	if len(r.Locus) > 0 {
		weight++
	}

	seen := map[string]bool{}
	for _, a := range r.Provenance {
		if a.Verified {
			weight += 2
			break
		}
	}
	for _, a := range r.Provenance {
		if a.SessionID != "" {
			seen[a.SessionID] = true
		}
		if len(seen) >= 3 {
			break
		}
	}
	if len(seen) > 1 {
		weight += 2 * (len(seen) - 1)
	}
	return weight
}

// HasExplicitAnchor reports an explicit remember, including one added to
// an existing distilled record. Upsert preserves the original origin.
func HasExplicitAnchor(r factmerge.Record) bool {
	for _, a := range r.Provenance {
		if a.Transcript == "" && a.Line == 0 && (a.SessionID == "" || !a.AddedAt.IsZero()) {
			return true
		}
	}
	return false
}

func topicOf(r factmerge.Record) string {
	if len(r.Paths) == 0 {
		return "uncategorized"
	}
	parts := strings.SplitN(r.Paths[0], ".", 3)
	return strings.Join(parts[:min(2, len(parts))], ".")
}

// Collect makes a query-independent library. Explicit writes and imports are
// outside the automatic budget. A score band is shared across topics before
// another item in the same topic wins. Never alter lifecycle or merge text.
func Collect(records []factmerge.Record, budget int) ([]factmerge.Record, Collection) {
	budget = max(0, budget)
	stats := Collection{Budget: budget, Stored: len(records), Topics: map[string]int{}}
	keep := make([]bool, len(records))
	choices := make([]choice, 0, len(records))
	for i, r := range records {
		if r.Status != factmerge.StatusActive || !IsFactRecord(r) {
			continue
		}
		stats.Active++
		switch {
		case r.Origin != OriginDistilled || HasExplicitAnchor(r):
			keep[i] = true
			stats.Pinned++
		case ActivityOnly(r.Text):
			stats.Activity++
		default:
			choices = append(choices, choice{index: i, topic: topicOf(r), score: priority(r)})
		}
	}
	sort.Slice(choices, func(i, j int) bool {
		a, b := choices[i], choices[j]
		if a.score != b.score {
			return a.score > b.score
		}
		x, y := records[a.index], records[b.index]
		if !x.UpdatedAt.Equal(y.UpdatedAt) {
			return x.UpdatedAt.After(y.UpdatedAt)
		}
		return x.ID < y.ID
	})
	type bucket struct {
		topic string
		band  int
	}
	counts := map[bucket]int{}
	for i, c := range choices {
		k := bucket{c.topic, c.score / 4}
		choices[i].round = counts[k]
		counts[k]++
	}
	sort.SliceStable(choices, func(i, j int) bool {
		a, b := choices[i], choices[j]
		if a.score/4 != b.score/4 {
			return a.score/4 > b.score/4
		}
		return a.round < b.round
	})
	// Identical text filed under multiple paths needs one slot per
	// branch. Do not fold on lexical similarity, numbers or case.
	type assertion struct{ branch, text string }
	seen := map[assertion]bool{}
	for _, c := range choices {
		if stats.Selected == budget {
			break
		}
		r := records[c.index]
		k := assertion{r.Branch, r.Text}
		if seen[k] {
			continue
		}
		seen[k] = true
		keep[c.index] = true
		stats.Selected++
	}
	stats.Deferred = len(choices) - stats.Selected
	result := make([]factmerge.Record, 0, stats.Pinned+stats.Selected)
	for i, r := range records {
		if keep[i] {
			stats.Topics[topicOf(r)]++
			result = append(result, r)
		}
	}
	return result, stats
}

// ForAgent is a read-only projection. Never pass the result to Write.
func ForAgent(brainDir string, records []factmerge.Record) ([]factmerge.Record, error) {
	n, err := ReadBudget(brainDir)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return records, nil
	}
	result, _ := Collect(records, n)
	return result, nil
}

func LoadForAgent(brainDir string, branch string) ([]factmerge.Record, error) {
	records, err := LoadVisible(brainDir)
	if err != nil {
		return nil, err
	}
	if branch != "" {
		eligible := records[:0]
		for _, r := range records {
			if r.Branch == branch {
				eligible = append(eligible, r)
			}
		}
		records = eligible
	}
	return ForAgent(brainDir, records)
}

// SelectSession keeps a shortlist across extraction chunks. Give one
// additional slot to a constraint that would otherwise be omitted. Existing
// IDs compete on exactly the same terms on replay: taking them out of the
// contest would admit another batch on every forced rebuild. They can still
// gain an additional citation without taking a new slot.
func SelectSession(pending, chunk []factmerge.Record, known map[string]bool, budget int) (shortlist, immediate []factmerge.Record, omitted int) {
	pool := pending
	for _, r := range chunk {
		pool = factmerge.Upsert(pool, r)
	}
	shortlist, _ = Collect(pool, min(2, budget))
	var reserve []factmerge.Record
	for _, r := range pool {
		if factmerge.IndexOf(shortlist, r.ID) < 0 && (KindOrInferred(r) == factmerge.KindInvariant || exception.MatchString(r.Text)) {
			reserve = append(reserve, r)
		}
	}
	if len(reserve) > 0 {
		extra, _ := Collect(reserve, 1)
		shortlist = append(shortlist, extra...)
	}
	for _, r := range pool {
		if factmerge.IndexOf(shortlist, r.ID) >= 0 {
			continue
		}
		if known[r.ID] {
			immediate = append(immediate, r)
		} else {
			omitted++
		}
	}
	return shortlist, immediate, omitted
}

var exception = regexp.MustCompile(`(?i)\b(unless|except|must not|never|cannot|do not|only after|only if|forbidden|prohibited)\b`)
