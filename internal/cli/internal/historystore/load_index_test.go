package historystore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	clibase "github.com/entireio/entire-brain/internal/cli/internal/base"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
)

func writeTestIndex(t *testing.T, content string) (string, *bmanifest.HistorySource) {
	t.Helper()
	brainDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(brainDir, "history"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brainDir, IndexPath), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return brainDir, &bmanifest.HistorySource{IndexPath: IndexPath}
}

func TestLoadIndexStreamingMatchesUnmarshal(t *testing.T) {
	cases := map[string]string{
		"full":                    `{"generated_at":"2026-12-04T03:00:00Z","records":[{"id":"a","kind":"turn","path":"p.jsonl","line":3,"summary":"s","terms":["x","y"],"tool_names":["Bash"]},{"id":"b","kind":"turn","path":"q.jsonl","line":9,"summary":"t"}],"warnings":["w1"]}`,
		"unknown keys skipped":    `{"future":{"nested":[1,2,3]},"records":[{"id":"a"}],"extra":"x"}`,
		"case-insensitive keys":   `{"RECORDS":[{"id":"a"}],"Generated_At":"2026-12-04T03:00:00Z"}`,
		"last duplicate wins":     `{"records":[{"id":"a"},{"id":"b"}],"records":[{"id":"c"}]}`,
		"duplicate keeps omitted": `{"records":[{"id":"a","path":"p","terms":["t"],"line":5}],"records":[{"id":"b"}]}`,
		"duplicate null element":  `{"records":[{"id":"a","path":"p"}],"records":[null]}`,
		"folded duplicate":        `{"RECORDS":[{"id":"b"}],"Records":[{}]}`,
		"null records":            `{"records":null}`,
		"empty records":           "{\"records\":[]}\n",
		"top-level null":          `null`,
		"surrounding whitespace":  " \n{\"records\":[{\"id\":\"a\"}]}\n\t ",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			var want Index
			if err := json.Unmarshal([]byte(content), &want); err != nil {
				t.Fatalf("fixture must be valid for json.Unmarshal: %v", err)
			}
			brainDir, source := writeTestIndex(t, content)
			got, err := LoadIndex(brainDir, source)
			if err != nil {
				t.Fatalf("LoadIndex: %v", err)
			}
			got.ContentIdentity, got.StorageIdentity = "", ""
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("streaming decode differs from json.Unmarshal:\n got %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestLoadIndexStreamingRejectsWhatUnmarshalRejects(t *testing.T) {
	cases := []string{
		`{"records":[{"id":"a"}]} trailing`,
		`{"records":[{"id":"a"}]}{}`,
		`{"records":[{"id":"a"}`,
		`{"records":{"id":"a"}}`,
		`[{"id":"a"}]`,
		`{"records":[{"line":"three"}]}`,
		``,
	}
	for _, content := range cases {
		var probe Index
		if err := json.Unmarshal([]byte(content), &probe); err == nil {
			t.Fatalf("fixture %q must be rejected by json.Unmarshal", content)
		}
		brainDir, source := writeTestIndex(t, content)
		if _, err := LoadIndex(brainDir, source); err == nil || !strings.Contains(err.Error(), "decode history index") {
			t.Fatalf("content %q: want a decode error, got %v", content, err)
		}
	}
}

func TestLoadIndexIntegrityChecksStillCoverWholeFile(t *testing.T) {
	content := `{"generated_at":"2026-12-04T03:00:00Z","records":[{"id":"a"}]}`
	digest := IndexBytesFingerprint([]byte(content))

	brainDir, source := writeTestIndex(t, content)
	source.IndexBytes = int64(len(content))
	source.IndexSHA256 = digest
	source.IndexDigest = digest
	source.Records = 1
	source.RecordsFingerprint = "sha256:" + strings.Repeat("0", 64)
	source.GeneratedAt = time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
	index, err := LoadIndex(brainDir, source)
	if err != nil {
		t.Fatalf("LoadIndex: %v", err)
	}
	if index.ContentIdentity != digest || index.RecordsFingerprint != source.RecordsFingerprint {
		t.Fatalf("identities not populated: %+v", index)
	}

	wrongDigest := *source
	wrongDigest.IndexDigest = "sha256:" + strings.Repeat("1", 64)
	if _, err := LoadIndex(brainDir, &wrongDigest); err == nil || !strings.Contains(err.Error(), "digest does not match") {
		t.Fatalf("want digest mismatch, got %v", err)
	}
	wrongSize := *source
	wrongSize.IndexBytes++
	if _, err := LoadIndex(brainDir, &wrongSize); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("want size mismatch, got %v", err)
	}
	wrongCount := *source
	wrongCount.Records = 2
	if _, err := LoadIndex(brainDir, &wrongCount); err == nil || !strings.Contains(err.Error(), "record count mismatch") {
		t.Fatalf("want record count mismatch, got %v", err)
	}

	// A corrupt file whose digest also mismatches reports the digest first, as
	// the whole-file read did.
	corruptDir, corrupt := writeTestIndex(t, `{"records":[`)
	corrupt.IndexDigest = digest
	if _, err := LoadIndex(corruptDir, corrupt); err == nil || !strings.Contains(err.Error(), "digest does not match") {
		t.Fatalf("want digest mismatch before decode error, got %v", err)
	}
}

func TestLoadIndexRefusesOversizedIndex(t *testing.T) {
	t.Setenv("ENTIRE_BRAIN_MAX_SNAPSHOT_BYTES", "16")
	brainDir, source := writeTestIndex(t, `{"records":[{"id":"aaaaaaaaaaaaaaaa"}]}`)
	var bound *clibase.ReadBoundExceededError
	if _, err := LoadIndex(brainDir, source); !errors.As(err, &bound) {
		t.Fatalf("want the read bound error, got %v", err)
	}
}
