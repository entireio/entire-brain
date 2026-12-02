package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
)

func factIndexTestClock() time.Time { return time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC) }

func factIndexTestEnv(t *testing.T) base.EntireEnv {
	t.Helper()
	return base.EntireEnv{
		PluginConfigDir: t.TempDir(),
		PluginDataDir:   t.TempDir(),
		PluginStateDir:  t.TempDir(),
		PluginCacheDir:  t.TempDir(),
	}
}

func factIndexTestClone(t *testing.T, facts []factRecord) []factRecord {
	t.Helper()
	if facts == nil {
		return nil
	}
	encoded, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	var cloned []factRecord
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		t.Fatal(err)
	}
	return cloned
}

func factIndexTestRecord(id, text string) factRecord {
	return factRecord{
		ID: id, Text: text, Paths: []string{"architecture.index.rules"},
		Status: factStatusActive, Kind: factKindDecision, Branch: "main", Origin: "authored",
		CreatedAt: factIndexTestClock().Add(-48 * time.Hour), UpdatedAt: factIndexTestClock().Add(-24 * time.Hour),
	}
}

func factIndexTestCorpus() []factRecord {
	rng := rand.New(rand.NewSource(20261116))
	words := []string{"checkpoint", "retry", "backoff", "session", "mysql", "cache", "apple", "banana", "café", "Привет", "東京大学", "数据库", "검색정책", "HTTPParser", "MySQL", "facts_query.go"}
	facts := make([]factRecord, 72)
	for i := range facts {
		terms := make([]string, 1+rng.Intn(28))
		for j := range terms {
			terms[j] = words[rng.Intn(len(words))]
		}
		facts[i] = factIndexTestRecord(fmt.Sprintf("mixed-%03d", i), strings.Join(terms, " "))
		facts[i].UpdatedAt = factIndexTestClock().Add(-time.Duration(rng.Intn(50)) * time.Hour)
		facts[i].Paths = []string{[]string{"architecture.index.rules", "workflow.testing.rules", "preferences.coding.style"}[i%3]}
		facts[i].Kind = []string{"decision", "gotcha", "preference"}[i%3]
		facts[i].Branch = []string{"main", "feature/other"}[i%2]
		if i%9 == 0 {
			facts[i].Status = factmerge.StatusRetracted
		} else if i%13 == 0 {
			facts[i].Status = factmerge.StatusSuperseded
		}
		if i%11 == 0 {
			facts[i].Locus = []string{"facts_query.go"}
		}
		if i%17 == 0 && i+1 < len(facts) {
			facts[i].RelatedIDs = []string{fmt.Sprintf("mixed-%03d", i+1)}
		}
	}
	return facts
}

func TestFactIndexCodecMatchesDocumentTokens(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1, 72} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			t.Parallel()
			source := factIndexTestCorpus()[:count]
			digest, signatures, err := factIndexSourceRevision(context.Background(), "codec", source)
			if err != nil {
				t.Fatal(err)
			}
			index, data, err := prepareFactIndex(context.Background(), digest, source, signatures)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := decodeFactIndex(context.Background(), data, digest, signatures)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(index.lengths, decoded.lengths) || !reflect.DeepEqual(index.signatures, decoded.signatures) || !reflect.DeepEqual(index.terms, decoded.terms) {
				t.Fatal("codec lost document preparation")
			}
			again, againData, err := prepareFactIndex(context.Background(), digest, source, signatures)
			if err != nil || !bytes.Equal(data, againData) || !reflect.DeepEqual(index.lengths, again.lengths) {
				t.Fatalf("non-deterministic artifact: %v", err)
			}
			terms := map[string]bool{"absentzz": true}
			for i, record := range source {
				tokens := factSearchTokens(record)
				if decoded.lengths[i] != len(tokens) {
					t.Fatal("document length differs from scanner")
				}
				for _, term := range tokens {
					terms[term] = true
				}
			}
			for term := range terms {
				want := []factIndexPosting{}
				for i, record := range source {
					n := 0
					for _, token := range factSearchTokens(record) {
						if token == term {
							n++
						}
					}
					if n > 0 {
						want = append(want, factIndexPosting{i, n})
					}
				}
				got, err := decoded.postings(context.Background(), term)
				if err != nil || len(got) != len(want) {
					t.Fatalf("postings %q: %v %v; want %v", term, got, err, want)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("postings %q: got%v want%v", term, got, want)
					}
				}
			}
		})
	}
}

func TestFactIndexRevisionBindsEveryOrderedLexicalInputAndScope(t *testing.T) {
	t.Parallel()
	source := []factRecord{factIndexTestRecord("one", "checkpoint retry"), factIndexTestRecord("two", "backoff")}
	before, signatures, err := factIndexSourceRevision(context.Background(), "scope-a", source)
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"text", "taxonomy", "reorder", "delete", "insert", "scope"} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			changed := factIndexTestClone(t, source)
			scope := "scope-a"
			switch variant {
			case "text":
				changed[0].Text = "checkpoint other"
			case "taxonomy":
				changed[0].Paths = []string{"preferences.coding.rules"}
			case "reorder":
				changed[0], changed[1] = changed[1], changed[0]
			case "delete":
				changed = changed[1:]
			case "insert":
				changed = append(changed, factIndexTestRecord("new", "new text"))
			case "scope":
				scope = "scope-b"
			}
			after, _, err := factIndexSourceRevision(context.Background(), scope, changed)
			if err != nil || after == before {
				t.Fatalf("lexical revision ignored %s: %v", variant, err)
			}
		})
	}
	metadata := factIndexTestClone(t, source)
	metadata[0].ID = "current-id"
	metadata[0].Author = "new-author"
	metadata[0].Status = factStatusRetracted
	metadata[0].UpdatedAt = factIndexTestClock()
	metadata[0].Locus = []string{"new.go"}
	metadata[0].RelatedIDs = []string{"two"}
	metadata[0].Provenance = []factAnchor{{SessionID: "current-session"}}
	after, keys, err := factIndexSourceRevision(context.Background(), "scope-a", metadata)
	if err != nil || after != before || !reflect.DeepEqual(keys, signatures) {
		t.Fatalf("unindexed metadata changed lexical preparation: %v", err)
	}
}

func TestFactIndexCodecContainsNoRecordPayload(t *testing.T) {
	t.Parallel()
	record := factIndexTestRecord("identity-not-in-index", "checkpoint retry")
	record.Author = "author-not-in-index"
	record.Provenance = []factAnchor{{SessionID: "session-not-in-index"}}
	source := []factRecord{record}
	digest, signatures, err := factIndexSourceRevision(context.Background(), "payload", source)
	if err != nil {
		t.Fatal(err)
	}
	_, data, err := prepareFactIndex(context.Background(), digest, source, signatures)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{record.ID, record.Author, record.Provenance[0].SessionID} {
		if bytes.Contains(data, []byte(value)) {
			t.Fatalf("cache contains canonical payload %q", value)
		}
	}
}

func TestFactIndexCodecRejectsMalformedAndOversizedArtifacts(t *testing.T) {
	t.Parallel()
	source := []factRecord{factIndexTestRecord("one", "apple apple")}
	digest, keys, err := factIndexSourceRevision(context.Background(), "malformed", source)
	if err != nil {
		t.Fatal(err)
	}
	_, good, err := prepareFactIndex(context.Background(), digest, source, keys)
	if err != nil {
		t.Fatal(err)
	}
	headerSize := len(factIndexMagic) + sha256.Size*2 + 1
	variants := map[string][]byte{"empty": nil, "truncated": good[:len(good)-1], "oversized": make([]byte, int(factIndexMaxBytes)+1)}
	wrong := append([]byte(nil), good...)
	wrong[headerSize] ^= 1
	variants["checksum"] = wrong
	for name, body := range map[string][]byte{
		"magic":          append([]byte("badmagic"), good[len(factIndexMagic):len(good)-sha256.Size]...),
		"unknown-kind":   append(append([]byte(nil), good[:headerSize-1]...), 99),
		"document-count": binary.AppendUvarint(append([]byte(nil), good[:headerSize]...), factIndexMaxDocuments+1),
		"overflow":       append(append([]byte(nil), good[:headerSize]...), bytes.Repeat([]byte{255}, 11)...),
		"trailing":       append(append([]byte(nil), good[:len(good)-sha256.Size]...), 0),
		"term-span":      append(append([]byte(nil), good[:headerSize]...), 1, 2, 1, 5, 'a', 'a', 'a', 'a'),
		"posting-span":   append(append([]byte(nil), good[:headerSize]...), 1, 2, 1, 1, 'a', 5, 1, 1, 1, 1),
	} {
		variants[name] = sealFactIndex(body)
	}
	for name, data := range variants {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeFactIndex(context.Background(), data, digest, keys); err == nil {
				t.Fatal("accepted invalid artifact")
			}
		})
	}
	if _, err := decodeFactIndex(context.Background(), good, strings.Repeat("0", 64), keys); err == nil {
		t.Fatal("accepted wrong source")
	}
	if _, err := decodeFactIndex(context.Background(), good, digest, nil); err == nil {
		t.Fatal("accepted wrong source count")
	}
	marker, err := factIndexHeader(digest, factIndexBudgetKind)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeFactIndex(context.Background(), sealFactIndex(marker), digest, keys); !errors.Is(err, errFactIndexOverBudget) {
		t.Fatalf("budget marker: %v", err)
	}
}

func TestFactIndexCodecMalformedInputsStayBounded(t *testing.T) {
	t.Parallel()
	source := []factRecord{factIndexTestRecord("one", "apple apple retry"), factIndexTestRecord("two", "retry")}
	digest, keys, err := factIndexSourceRevision(context.Background(), "mutations", source)
	if err != nil {
		t.Fatal(err)
	}
	_, good, err := prepareFactIndex(context.Background(), digest, source, keys)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(26011))
	header := len(factIndexMagic) + sha256.Size*2 + 1
	for n := 0; n < 2000; n++ {
		body := append([]byte(nil), good[:len(good)-sha256.Size]...)
		position := header + rng.Intn(len(body)-header)
		body[position] = byte(rng.Intn(256))
		if n%3 == 0 {
			body = body[:position]
		}
		index, err := decodeFactIndex(context.Background(), sealFactIndex(body), digest, keys)
		if err == nil {
			if len(index.lengths) != len(keys) || len(index.terms) > factIndexMaxTerms {
				t.Fatal("unbounded decoded dimensions")
			}
			for _, term := range index.terms {
				_, _ = index.postings(context.Background(), term)
			}
		}
	}
}

func TestFactIndexCodecCancellationAndInputBounds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := []factRecord{factIndexTestRecord("one", "apple")}
	digest, keys, err := factIndexSourceRevision(context.Background(), "cancel", source)
	if err != nil {
		t.Fatal(err)
	}
	_, data, err := prepareFactIndex(context.Background(), digest, source, keys)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = factIndexSourceRevision(ctx, "cancel", source); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, _, err = prepareFactIndex(ctx, digest, source, keys); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = decodeFactIndex(ctx, data, digest, keys); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	record := factIndexTestRecord("large", strings.Repeat("x", factIndexMaxRecordBytes+1))
	if _, err = factIndexRecordSignature(record); !errors.Is(err, errFactIndexBudget) {
		t.Fatal("accepted oversized lexical input")
	}
}

// Pin existing v2 bytes across streaming counts, sparse documents and a varint boundary.
func TestFactIndexCodecKeepsExistingV2Encoding(t *testing.T) {
	t.Parallel()
	records := []factRecord{
		factIndexTestRecord("first", strings.Repeat("retry ", 129)+"CheckpointOpen 漢字Alpha"),
		factIndexTestRecord("gap", "unrelated missing"),
		factIndexTestRecord("repeat", "retry retry checkpoint"),
		factIndexTestRecord("empty", ""),
	}
	records[0].Paths = []string{"architecture.sync.retry"}
	digest, signatures, err := factIndexSourceRevision(context.Background(), "encoder-v2-compatibility", records)
	if err != nil {
		t.Fatal(err)
	}
	_, data, err := prepareFactIndex(context.Background(), digest, records, signatures)
	if err != nil {
		t.Fatal(err)
	}
	const previous = "bc7b625ac442d0601355c985c5294c7f4f87c358ef754894d89b9946be03e724"
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != previous {
		t.Fatalf("existing v2 bytes changed: got %s; want %s", got, previous)
	}
}
