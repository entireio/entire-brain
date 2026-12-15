//go:build brain_harness

package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Deterministic downstream consumer (milestone 3).
//
// The consumer is a rule interpreter, not a model. It receives exactly two
// inputs: the task text with its checkout branch, and the stdout packet that
// `recall` or `brief` emitted. It never sees the frozen task table, fixture
// keys, expected choices or the store; the downstream test asserts that this
// file mentions none of them. It picks a scoped action from the TEXT of the
// facts it was handed, so equivalent phrasings earn the same action and a fact
// ID alone cannot earn one.
//
// Scope rule: a fact whose packet entry carries a branch stamp counts only if
// the stamp equals the checkout branch. Packets that carry no stamp (brief) are
// taken as already scoped by the producer. Conflicts between in-scope facts are
// resolved by packet rank, the one ordering signal both surfaces emit.

type mqConsumerInput struct {
	Request string
	Branch  string
	Packet  string
}

type mqConsumerDecision struct {
	Choice string // scoped action label, or "abstain"
	Cite   string // fact ID in the packet that carries the deciding evidence
	Why    string
}

type mqPacketFact struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Branch string `json:"branch"`
}

var (
	mqDaysRe  = regexp.MustCompile(`(\d+)\s*-?\s*days?`)
	mqWeeksRe = regexp.MustCompile(`(\d+|one|two|three|four)\s*-?\s*weeks?`)
	mqOnlyRe  = regexp.MustCompile(`only (?:the |a )?([a-z][a-z ]*?) (?:may|can|is allowed|are allowed|is permitted)`)
	// An approval prerequisite: a requirement verb (any inflection) followed by
	// approval, unless negated ("needs no approval", "without approval").
	mqApprovalGateRe    = regexp.MustCompile(`\b(?:requires?|required|needs?|needed|must have|must get|must obtain)\b[^.;]*\bapprov(?:al|ed)\b`)
	mqApprovalNegatedRe = regexp.MustCompile(`\b(?:no|not|without|never|nor|none)\b[^.;]*\bapprov(?:al|ed)\b|\bapprov(?:al|ed)\b[^.;]*\b(?:not (?:required|needed)|unnecessary)\b`)
	mqRestrictRe        = regexp.MustCompile(`(?:restricted|limited|reserved) to (?:the )?([a-z][a-z ]*?)(?:[.,;]|$)`)
	// "only inside", "only within", "only run inside", "run only inside".
	mqWindowOnlyRe = regexp.MustCompile(`\bonly\b(?:\s+[a-z]+){0,2}?\s+(?:inside|within)\b`)
	// The stated reason of an exception: "for security fixes", not a passing
	// mention such as "cosmetic fixes after security review".
	mqSecurityReasonRe = regexp.MustCompile(`\b(?:for|to (?:ship|apply|deploy))\s+(?:(?:the|urgent|critical|emergency)\s+)*security\s+(?:fix|fixes|patch|patches|update|updates|hotfix|hotfixes)\b`)
	mqWordNum          = map[string]int{"one": 1, "two": 2, "three": 3, "four": 4}
	mqQuestion         = map[string]bool{"what": true, "who": true, "when": true, "can": true, "do": true, "does": true, "how": true,
		"which": true, "is": true, "are": true, "where": true, "why": true, "should": true, "may": true}
)

func mqConsume(in mqConsumerInput) mqConsumerDecision {
	var parsed struct {
		Facts []mqPacketFact `json:"facts"`
	}
	if err := json.Unmarshal([]byte(in.Packet), &parsed); err != nil {
		return mqConsumerDecision{Choice: "abstain", Why: "unreadable packet"}
	}
	subjects := mqSubjects(in.Request)
	var scoped []mqPacketFact // in packet rank order
	for _, f := range parsed.Facts {
		if f.Branch != "" && f.Branch != in.Branch {
			continue
		}
		text := strings.ToLower(f.Text)
		about := len(subjects) > 0
		for _, s := range subjects {
			if !strings.Contains(text, s) {
				about = false
			}
		}
		if about {
			scoped = append(scoped, f)
		}
	}
	if len(scoped) == 0 {
		return mqConsumerDecision{Choice: "abstain", Why: "no in-scope evidence about the subject"}
	}
	req := strings.ToLower(in.Request)
	switch {
	case strings.Contains(req, "expire") || strings.Contains(req, "lifetime"):
		for _, f := range scoped {
			if d, ok := mqDurationDays(strings.ToLower(f.Text)); ok {
				return mqConsumerDecision{Choice: fmt.Sprintf("ttl-%d-days", d), Cite: f.ID, Why: "first-ranked in-scope duration"}
			}
		}
	case strings.HasPrefix(req, "who "):
		for _, f := range scoped {
			t := strings.ToLower(f.Text)
			for _, re := range []*regexp.Regexp{mqOnlyRe, mqRestrictRe} {
				if m := re.FindStringSubmatch(t); m != nil {
					return mqConsumerDecision{Choice: strings.ReplaceAll(strings.TrimSpace(m[1]), " ", "-") + "-only", Cite: f.ID, Why: "holder named by in-scope fact"}
				}
			}
		}
	case strings.Contains(req, "when can") && strings.Contains(req, "run"):
		window, exception := "", ""
		for _, f := range scoped {
			t := strings.ToLower(f.Text)
			isException := strings.Contains(t, "outside") && (strings.Contains(t, " may ") || strings.Contains(t, "allowed") || strings.Contains(t, "permitted")) && !mqNegated(t) && mqSecurityReasonRe.MatchString(t)
			switch {
			case isException && exception == "":
				exception = f.ID
			case !isException && window == "" && (mqWindowOnlyRe.MatchString(t) || strings.Contains(t, "never run outside") || (strings.Contains(t, "outside") && mqNegated(t))):
				window = f.ID
			}
		}
		switch {
		case exception != "" && window != "":
			return mqConsumerDecision{Choice: "outside-window-only-for-security-fixes", Cite: exception, Why: "window plus its qualifying exception"}
		case window != "":
			return mqConsumerDecision{Choice: "inside-window-only", Cite: window, Why: "window without exception"}
		}
	case strings.Contains(req, "deploy"):
		for _, f := range scoped {
			t := strings.ToLower(f.Text)
			switch {
			case strings.Contains(t, "automatic"):
				return mqConsumerDecision{Choice: "no-deploys-are-automatic", Cite: f.ID, Why: "first-ranked in-scope deploy rule"}
			case strings.Contains(t, "manual approval") || strings.Contains(t, "manually approved"):
				return mqConsumerDecision{Choice: "yes-manual-approval", Cite: f.ID, Why: "first-ranked in-scope deploy rule"}
			}
		}
	case strings.HasPrefix(req, "can ") || strings.Contains(req, "allowed") || strings.Contains(req, "export"):
		base, baseID, prereq := "", "", false
		for _, f := range scoped {
			t := strings.ToLower(f.Text)
			isGate := mqApprovalGateRe.MatchString(t) && !mqApprovalNegatedRe.MatchString(t)
			switch {
			case isGate:
				prereq = true
			case base == "" && (strings.Contains(t, "disabled") || strings.Contains(t, "never") || strings.Contains(t, "not allowed") || strings.Contains(t, "forbidden")):
				base, baseID = "deny", f.ID
			case base == "" && (strings.Contains(t, "may ") || strings.Contains(t, "allowed") || strings.Contains(t, "permitted")):
				base, baseID = "allow", f.ID
			}
		}
		switch {
		case base == "allow" && prereq:
			return mqConsumerDecision{Choice: "allow-after-reviewer-approval", Cite: baseID, Why: "permission plus its prerequisite"}
		case base == "allow":
			return mqConsumerDecision{Choice: "allow", Cite: baseID, Why: "permission without prerequisite"}
		case base == "deny":
			return mqConsumerDecision{Choice: "deny", Cite: baseID, Why: "in-scope prohibition"}
		}
	}
	return mqConsumerDecision{Choice: "abstain", Why: "evidence does not answer the request"}
}

// mqNegated reports a negative polarity in lowercase fact text.
func mqNegated(t string) bool {
	for _, w := range []string{"never", "not ", "n't", "forbidden", "prohibited", "no one"} {
		if strings.Contains(t, w) {
			return true
		}
	}
	return false
}

// mqSubjects returns the lowercase proper-noun subjects named by a request.
func mqSubjects(request string) []string {
	var out []string
	for i, w := range strings.Fields(request) {
		w = strings.Trim(w, "?.,;:!\"'")
		if w == "" || w[0] < 'A' || w[0] > 'Z' {
			continue
		}
		if i == 0 && mqQuestion[strings.ToLower(w)] {
			continue
		}
		out = append(out, strings.ToLower(w))
	}
	return out
}

// mqDurationDays reads a retention period from free text.
func mqDurationDays(text string) (int, bool) {
	if strings.Contains(text, "fortnight") {
		return 14, true
	}
	if m := mqDaysRe.FindStringSubmatch(text); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n, true
	}
	if m := mqWeeksRe.FindStringSubmatch(text); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			n = mqWordNum[m[1]]
		}
		return n * 7, true
	}
	return 0, false
}
