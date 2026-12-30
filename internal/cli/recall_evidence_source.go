package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

const evidenceInputBytes = 128 * 1024

// Offsets address UTF-8 bytes of the decoded JSON string at JSONPointer, or
// the original file when JSONPointer is empty. SourceSHA256 binds the entire
// canonical file; ContentSHA256 binds that string. Line addresses the JSONL
// record (1 for a JSON document). No model-generated text enters this type.
type evidenceSpan struct {
	ID            string `json:"id"`
	SessionID     string `json:"session_id"`
	Branch        string `json:"branch"`
	Path          string `json:"path"`
	Line          int    `json:"line"`
	JSONPointer   string `json:"json_pointer,omitempty"`
	Role          string `json:"role,omitempty"`
	Timestamp     string `json:"timestamp,omitempty"`
	SourceSHA256  string `json:"source_sha256"`
	ContentSHA256 string `json:"content_sha256"`
	StartByte     int    `json:"start_byte"`
	EndByte       int    `json:"end_byte"`
	Text          string `json:"text"`
}

type evidenceField struct {
	text, pointer, role, timestamp string
	line                           int
}
type evidenceCandidates struct {
	Spans           []evidenceSpan
	Warnings        []string
	State           string
	InputTruncated  bool
	SessionsScanned int
	SessionsMatched int
}

func evidenceHash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// Empty-line boundaries preserve code fences, table rows and original CRLF.
func evidenceBlocks(text string) [][2]int {
	var out [][2]int
	start, offset := 0, 0
	fence := ""
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if indent <= 3 && len(trimmed) >= 3 && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			n := 0
			for n < len(trimmed) && trimmed[n] == trimmed[0] {
				n++
			}
			if fence == "" {
				fence = trimmed[:n]
			} else if fence[0] == trimmed[0] && n >= len(fence) && strings.TrimSpace(trimmed[n:]) == "" {
				fence = ""
			}
		}
		if strings.TrimSpace(line) == "" && fence == "" {
			if strings.TrimSpace(text[start:offset]) != "" {
				out = append(out, [2]int{start, offset})
			}
			start = offset + len(line)
		}
		offset += len(line)
	}
	if strings.TrimSpace(text[start:offset]) != "" {
		out = append(out, [2]int{start, offset})
	}
	return out
}

// Explicit schemas prevent hidden reasoning, tool output and arbitrary metadata
// from becoming conversation evidence. String values are never normalized.
// User-role fields go through isWrapperRequest, the predicate every other
// request reader uses, so harness-injected text (system reminders, caveats,
// environment envelopes) is not returned as something the user said. Evidence
// is deliberately no stricter than the conversation reader: user text that
// itself starts with "<" is dropped there too. skipped counts the user fields
// withheld this way, so a session holding only those is not mistaken for
// unsupported content.
func evidenceJSONFields(obj map[string]any, prefix string, line int) (fields []evidenceField, skipped int) {
	timestamp := jsonString(obj["timestamp"])
	add := func(value any, pointer, role string) {
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			if role == "user" && isWrapperRequest(strings.TrimSpace(s)) {
				skipped++
				return
			}
			fields = append(fields, evidenceField{s, prefix + pointer, role, timestamp, line})
		}
	}
	// untypedText accepts {"text":...} blocks with no "type", which is how
	// compact v1 transcripts write user text.
	content := func(value any, pointer, role string, untypedText bool) {
		if role != "user" && role != "assistant" {
			return
		}
		if _, ok := value.(string); ok {
			add(value, pointer, role)
			return
		}
		if list, ok := value.([]any); ok {
			for i, v := range list {
				block := jsonMap(v)
				switch jsonString(block["type"]) {
				case "text", "input_text", "output_text":
					add(block["text"], fmt.Sprintf("%s/%d/text", pointer, i), role)
				case "":
					if untypedText {
						add(block["text"], fmt.Sprintf("%s/%d/text", pointer, i), role)
					}
				}
			}
		}
	}
	switch jsonString(obj["type"]) {
	case "event_msg":
		p := jsonMap(obj["payload"])
		switch jsonString(p["type"]) {
		case "user_message":
			add(p["message"], "/payload/message", "user")
		case "agent_message":
			add(p["message"], "/payload/message", "assistant")
		}
	case "response_item":
		p := jsonMap(obj["payload"])
		if jsonString(p["type"]) == "message" && jsonString(p["phase"]) != "analysis" {
			content(p["content"], "/payload/content", jsonString(p["role"]), false)
		}
	case "agent_message":
		add(obj["message"], "/message", "assistant")
	case "user", "assistant", "message":
		m := jsonMap(obj["message"])
		if len(m) == 0 {
			// Compact v1 keeps the turn's content at the record's top level
			// and its time in "ts". A null or empty "message" is absent too,
			// as in decodeTranscriptRecord.
			if timestamp == "" {
				timestamp = jsonString(obj["ts"])
			}
			content(obj["content"], "/content", jsonString(obj["type"]), true)
			break
		}
		role := jsonString(m["role"])
		if role == "" {
			role = jsonString(obj["type"])
		}
		content(m["content"], "/message/content", role, false)
	case "":
		content(obj["content"], "/content", jsonString(obj["role"]), false)
		// OpenCode document messages use info.role and text parts.
		role := jsonString(jsonMap(obj["info"])["role"])
		if role == "user" || role == "assistant" {
			if parts, ok := obj["parts"].([]any); ok {
				for i, v := range parts {
					p := jsonMap(v)
					if jsonString(p["type"]) == "text" {
						add(p["text"], fmt.Sprintf("/parts/%d/text", i), role)
					}
				}
			}
		}
	}
	return fields, skipped
}

func evidenceFields(data []byte, path string) ([]evidenceField, bool) {
	if !utf8.Valid(data) {
		return nil, true
	}
	text := string(data)
	trimmed := strings.TrimSpace(text)
	declaredJSON := strings.HasSuffix(strings.ToLower(path), ".json") || strings.HasSuffix(strings.ToLower(path), ".jsonl")
	structured := declaredJSON || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
	if !structured {
		return []evidenceField{{text: text, line: 1}}, false
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) == nil {
		if messages, ok := doc["messages"].([]any); ok {
			var fields []evidenceField
			skipped := 0
			for i, msg := range messages {
				f, n := evidenceJSONFields(jsonMap(msg), fmt.Sprintf("/messages/%d", i), 1)
				fields, skipped = append(fields, f...), skipped+n
			}
			return fields, len(fields) == 0 && skipped == 0
		}
		fields, skipped := evidenceJSONFields(doc, "", 1)
		return fields, len(fields) == 0 && skipped == 0
	}
	var fields []evidenceField
	skipped := 0
	incomplete := false
	// A bracket prefix alone does not make a plain-text transcript JSON.
	// Recognized JSON must still fail closed, including unsupported schemas.
	detectedJSON := json.Valid(data)
	for i, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var obj map[string]any
		if json.Valid(line) {
			detectedJSON = true
		}
		if json.Unmarshal(line, &obj) != nil {
			incomplete = true
			continue
		}
		f, n := evidenceJSONFields(obj, "", i+1)
		fields, skipped = append(fields, f...), skipped+n
	}
	if !declaredJSON && !detectedJSON {
		return []evidenceField{{text: text, line: 1}}, false
	}
	return fields, incomplete || (len(fields) == 0 && skipped == 0)
}

func collectEvidence(ctx context.Context, brainDir, branch, query string, limit, outputBudget int) (evidenceCandidates, error) {
	c := evidenceCandidates{Spans: []evidenceSpan{}, State: "available"}
	// Keep the research pool at the default output budget, but let larger
	// requests retrieve larger blocks and more context before exact packing.
	candidateBudget := max(evidenceCandidateBytes, 3*outputBudget)
	manifest, err := bmanifest.Load(brainDir)
	if err != nil {
		c.State = "unavailable"
		c.Warnings = append(c.Warnings, "session manifest unavailable")
		return c, nil
	}
	if manifest == nil || manifest.Sources == nil || manifest.Sources.Sessions == nil {
		c.State = "unavailable"
		c.Warnings = append(c.Warnings, "no canonical sessions declared; absence of evidence is not evidence of absence")
		return c, nil
	}
	// Facts are retrieval handles only. Never substitute distilled claims for bytes.
	anchored := map[string]bool{}
	facts, err := factstore.LoadVisible(brainDir)
	if err != nil {
		c.Warnings = append(c.Warnings, "fact store unavailable; searching canonical sessions only")
	} else {
		for _, f := range rankFacts(facts, query, limit, false) {
			for _, a := range f.Provenance {
				anchored[a.SessionID] = true
			}
		}
	}
	type doc struct {
		fields  []evidenceField
		session exportSession
		hash    string
		score   int
	}
	var docs []doc
	seen := map[string]exportSession{}
	total := 0
	for _, s := range manifest.Sources.Sessions.Sessions {
		b := strings.TrimSpace(s.Branch)
		if b == "" {
			b = strings.TrimSpace(manifest.Sources.Sessions.DefaultBranch)
		}
		if b == "" {
			b = strings.TrimSpace(manifest.DefaultBranch)
		}
		if b == "" {
			b = distillDefaultBranch
		}
		if b != branch {
			continue
		}
		if prev, ok := seen[s.SessionID]; ok {
			if prev.TranscriptPath != s.TranscriptPath || !prev.CreatedAt.Equal(s.CreatedAt) {
				return c, fmt.Errorf("ambiguous session identity in evidence branch")
			}
			continue
		}
		seen[s.SessionID] = s
		if err := ctx.Err(); err != nil {
			return c, err
		}
		if c.SessionsScanned >= 128 || total >= 32*1024*1024 {
			c.InputTruncated = true
			// Continue checking manifest identities after bounded source reads
			// stop. A later conflicting identity invalidates earlier anchors.
			continue
		}
		c.SessionsScanned++
		data, err := readCanonicalHistoryTranscript(ctx, brainDir, s.TranscriptPath)
		if err != nil {
			if ctx.Err() != nil {
				return c, ctx.Err()
			}
			c.State = "partial"
			c.Warnings = append(c.Warnings, fmt.Sprintf("canonical session %s unavailable", s.SessionID))
			continue
		}
		if total+len(data) > 32*1024*1024 {
			c.InputTruncated = true
			total = 32 * 1024 * 1024
			continue
		}
		total += len(data)
		fields, incomplete := evidenceFields(data, s.TranscriptPath)
		if incomplete {
			c.State = "partial"
			c.Warnings = append(c.Warnings, fmt.Sprintf("session %s contains unreadable or unsupported conversation content", s.SessionID))
		}
		var visible strings.Builder
		for _, f := range fields {
			visible.WriteString(f.text)
			visible.WriteByte('\n')
		}
		score := evidenceQueryScore(visible.String(), query)
		if anchored[s.SessionID] {
			score++
		}
		if score > 0 && len(fields) > 0 {
			docs = append(docs, doc{fields, s, evidenceHash(data), score})
		}
	}
	sort.SliceStable(docs, func(i, j int) bool { return docs[i].score > docs[j].score })
	c.SessionsMatched = len(docs)
	if len(docs) > limit {
		docs = docs[:limit]
		c.InputTruncated = true
	}
	// Rank bounded per-session pools before applying the global input ceiling.
	// Round-robin admission prevents a long first session from consuming every
	// candidate slot. No gold labels, answer strings or inferred facts are used.
	pools := make([][]evidenceRankedSpan, len(docs))
	for di, d := range docs {
		scanned := 0
		for _, f := range d.fields {
			timestamp := f.timestamp
			if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
				timestamp = ""
				if !d.session.CreatedAt.IsZero() {
					timestamp = d.session.CreatedAt.UTC().Format(time.RFC3339)
				}
			}
			contentHash := evidenceHash([]byte(f.text))
			for _, r := range evidenceBlocks(f.text) {
				if scanned >= 4096 {
					c.InputTruncated = true
					break
				}
				scanned++
				span := evidenceSpan{SessionID: d.session.SessionID, Branch: branch, Path: filepath.ToSlash(d.session.TranscriptPath), Line: f.line, JSONPointer: f.pointer, Role: f.role, Timestamp: timestamp, SourceSHA256: d.hash, ContentSHA256: contentHash, StartByte: r[0], EndByte: r[1], Text: f.text[r[0]:r[1]]}
				cost := evidenceCandidateCost(span)
				if cost > candidateBudget {
					c.InputTruncated = true
					continue
				}
				identity, _ := json.Marshal([]any{branch, span.SessionID, span.Path, span.SourceSHA256, span.Line, span.JSONPointer, span.ContentSHA256, r[0], r[1]})
				span.ID = "span:" + evidenceHash(identity)
				score := float64(evidenceQueryScore(span.Text, query) + 1)
				// Query coverage per length keeps lengthy generic advice from dominating
				// concise user evidence, while still retaining relevant assistant answers.
				length := len(span.Text)
				if length < 512 {
					length = 512
				}
				score /= math.Sqrt(float64(length))
				if span.Role == "user" {
					score *= 1.5
				}
				ranked := evidenceRankedSpan{span, score, scanned, cost}
				pool := pools[di]
				if len(pool) < 128 {
					pool = append(pool, ranked)
				} else {
					c.InputTruncated = true
					worst := 0
					for i := range pool {
						if evidenceRankedBefore(pool[worst], pool[i]) {
							worst = i
						}
					}
					if evidenceRankedBefore(ranked, pool[worst]) {
						pool[worst] = ranked
					}
				}
				pools[di] = pool
			}
			if scanned >= 4096 {
				c.InputTruncated = true
				break
			}
		}
		sort.SliceStable(pools[di], func(i, j int) bool { return evidenceRankedBefore(pools[di][i], pools[di][j]) })
		pools[di] = evidenceInterleaveRoles(pools[di])
	}
	inputSize := 0
	for round := 0; round < 128; round++ {
		for _, pool := range pools {
			if round >= len(pool) {
				continue
			}
			item := pool[round]
			if len(c.Spans) >= 128 || inputSize+item.cost > candidateBudget {
				c.InputTruncated = true
				continue
			}
			c.Spans = append(c.Spans, item.span)
			inputSize += item.cost
		}
	}
	if c.InputTruncated {
		c.Warnings = append(c.Warnings, fmt.Sprintf("candidate limits omitted context before selection (candidate byte limit %d; at most 128 blocks from %d matched sessions)", candidateBudget, limit))
	}
	if c.State == "partial" && len(c.Spans) == 0 {
		c.State = "unavailable"
	}
	return c, nil
}

// Minimum admission budget, retained for the default 8 KiB output request.
const evidenceCandidateBytes = 24 * 1024

// Charge compact candidate text and metadata consistently with the research
// pool. This is an internal admission estimate, not the public output size.
type evidenceCandidateField struct {
	Line   int         `json:"line"`
	Role   string      `json:"role,omitempty"`
	At     string      `json:"at,omitempty"`
	Blocks [][2]string `json:"blocks"`
}

type evidenceRankedSpan struct {
	span  evidenceSpan
	score float64
	order int
	cost  int
}

func evidenceRankedBefore(a, b evidenceRankedSpan) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.order < b.order
}

func evidenceCandidateCost(s evidenceSpan) int {
	// Upper-bound a compact block plus its field/source metadata. Public output
	// still carries full anchors and is charged against the separate output cap.
	b, _ := json.Marshal([2]string{"b127", s.Text})
	cost := len(b) + 160
	// RFC3339 permits arbitrarily long fractional seconds. Charge actual field
	// metadata when it exceeds the ordinary allowance instead of undercounting it.
	field, _ := json.Marshal(evidenceCandidateField{Line: s.Line, Role: s.Role, At: s.Timestamp, Blocks: [][2]string{{"b127", s.Text}}})
	if actual := len(field) + 64; actual > cost {
		cost = actual
	}
	return cost
}

// Conversation matching uses positive term coverage. History's specialist
// code heuristics and long-record penalty can otherwise cancel real matches.
// Singular/plural expansion affects retrieval only, never original source text.
func evidenceQueryScore(text, query string) int {
	normalized := normalizeHistorySearchText(text)
	score := 0
	for _, term := range historyQueryTerms(query) {
		if strings.Contains(normalized, term) {
			score++
			continue
		}
		if len(term) > 3 && strings.HasSuffix(term, "s") && !strings.HasSuffix(term, "ss") && strings.Contains(normalized, strings.TrimSuffix(term, "s")) {
			score++
		}
	}
	if score == 0 && historyTextMatchesQuery(text, query) {
		return 1
	}
	return score
}

// Give both speakers an opportunity before filling the remaining slots.
// Two user blocks then one assistant/unknown block preserve user histories
// without excluding answers that exist only in assistant messages.
func evidenceInterleaveRoles(pool []evidenceRankedSpan) []evidenceRankedSpan {
	var users, others []evidenceRankedSpan
	for _, item := range pool {
		if item.span.Role == "user" {
			users = append(users, item)
		} else {
			others = append(others, item)
		}
	}
	out := make([]evidenceRankedSpan, 0, len(pool))
	u, a := 0, 0
	for u < len(users) || a < len(others) {
		for n := 0; n < 2 && u < len(users); n++ {
			out = append(out, users[u])
			u++
		}
		if a < len(others) {
			out = append(out, others[a])
			a++
		}
	}
	return out
}
