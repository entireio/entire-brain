package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// decodeScanCacheWhole is the whole-value decode loadHistoryScanCache used
// before it streamed; the streaming decode must agree with it.
func decodeScanCacheWhole(t *testing.T, raw string) (historyScanCache, bool) {
	t.Helper()
	var cache historyScanCache
	if err := json.NewDecoder(strings.NewReader(raw)).Decode(&cache); err != nil {
		return historyScanCache{}, false
	}
	return cache, true
}

func writeScanCacheRaw(t *testing.T, dir, raw string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := io.WriteString(gz, raw); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, historyScanCachePath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func scanCacheWithoutRecords(cache historyScanCache) historyScanCache {
	if cache.Files == nil {
		return cache
	}
	files := make(map[string]historyScanCacheEntry, len(cache.Files))
	for rel, entry := range cache.Files {
		entry.Records = nil
		files[rel] = entry
	}
	cache.Files = files
	return cache
}

func TestHistoryScanCacheStreamingMatchesWholeDecode(t *testing.T) {
	head := fmt.Sprintf(`"version":%d,"extractor_version":%d`, historyScanCacheWireVersion, historyScanCacheVersion)
	entry := `{"size":10,"mod_unix_nano":20,"content_digest":"sha256:a","records":[{"id":"r1","path":"p.jsonl","line":3,"terms":["x"]},{"id":"r2"}],"incomplete_exchanges":2,"warnings":["w"]}`
	cases := map[string]string{
		"full":                     `{` + head + `,"files":{"a.jsonl":` + entry + `,"b.jsonl":{"size":1}},"failures":{"c.jsonl":{"content_digest":"sha256:c","reason":"bad"}}}`,
		"unknown keys skipped":     `{"future":{"nested":[1,2]},` + head + `,"files":{"a.jsonl":` + entry + `},"extra":"x"}`,
		"case-insensitive keys":    `{"VERSION":10,"Extractor_Version":16,"FILES":{"a.jsonl":{"SIZE":4,"Records":[{"id":"r"}]}}}`,
		"repeated files key":       `{` + head + `,"files":{"a.jsonl":` + entry + `},"files":{"b.jsonl":{"size":2}}}`,
		"repeated entry key":       `{` + head + `,"files":{"a.jsonl":` + entry + `,"a.jsonl":{"size":7}}}`,
		"null entry":               `{` + head + `,"files":{"a.jsonl":null}}`,
		"null files":               `{` + head + `,"files":null}`,
		"null files then object":   `{` + head + `,"files":null,"files":{"a.jsonl":{"size":1}}}`,
		"repeated failures key":    `{` + head + `,"files":{},"failures":{"a":{"reason":"x"}},"failures":{"b":{"reason":"y"}}}`,
		"empty files":              `{` + head + `,"files":{}}`,
		"top-level null":           `null`,
		"trailing value ignored":   `{` + head + `,"files":{"a.jsonl":{"size":1}}} {"files":{}}`,
		"trailing garbage ignored": `{` + head + `,"files":{"a.jsonl":{"size":1}}} garbage`,
		"old wire version":         `{"version":9,"extractor_version":16,"files":{"a.jsonl":{"size":1}}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			whole, ok := decodeScanCacheWhole(t, raw)
			if !ok {
				t.Fatalf("fixture must decode whole: %s", raw)
			}
			for _, skipRecords := range []bool{false, true} {
				got, err := decodeHistoryScanCache(strings.NewReader(raw), skipRecords)
				if err != nil {
					t.Fatalf("skipRecords=%t: %v", skipRecords, err)
				}
				want := whole
				if skipRecords {
					want = scanCacheWithoutRecords(whole)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("skipRecords=%t: streaming decode differs:\n got %+v\nwant %+v", skipRecords, got, want)
				}
			}
		})
	}
}

func TestHistoryScanCacheStreamingRejectsWhatWholeDecodeRejects(t *testing.T) {
	for _, raw := range []string{
		`{"version":10,"files":{"a.jsonl":{"size":1}}`,
		`{"version":10,"files":[{"size":1}]}`,
		`{"version":"ten","files":{}}`,
		`{"files":{"a.jsonl":{"size":"big"}}}`,
		`{"files":{"a.jsonl":{"records":{"id":"r"}}}}`,
		`[]`,
		`"cache"`,
		``,
	} {
		if _, ok := decodeScanCacheWhole(t, raw); ok {
			t.Fatalf("fixture %q must be rejected by the whole decode", raw)
		}
		for _, skipRecords := range []bool{false, true} {
			if _, err := decodeHistoryScanCache(strings.NewReader(raw), skipRecords); err == nil {
				t.Fatalf("content %q skipRecords=%t: want an error", raw, skipRecords)
			}
		}
	}
}

func TestHistoryScanCacheLoadsKeepBounds(t *testing.T) {
	for _, load := range []func(string) historyScanCache{loadHistoryScanCache, loadHistoryScanCacheMetadata} {
		dir := t.TempDir()
		t.Setenv("ENTIRE_BRAIN_MAX_SNAPSHOT_BYTES", "2048")
		raw := fmt.Sprintf(`{"version":%d,"extractor_version":%d,"files":{"kept":{"size":1}}}`, historyScanCacheWireVersion, historyScanCacheVersion)
		writeScanCacheRaw(t, dir, raw)
		if len(load(dir).Files) != 1 {
			t.Fatal("valid cache not reused")
		}
		path := filepath.Join(dir, historyScanCachePath)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, make([]byte, 4096)...), 0o600); err != nil {
			t.Fatal(err)
		}
		if len(load(dir).Files) != 0 {
			t.Fatal("oversized compressed input accepted")
		}
		bomb := fmt.Sprintf(`{"version":%d,"extractor_version":%d,"files":{"kept":{"size":1,"content_digest":"%s"}}}`, historyScanCacheWireVersion, historyScanCacheVersion, strings.Repeat("a", 8192))
		writeScanCacheRaw(t, dir, bomb)
		if len(load(dir).Files) != 0 {
			t.Fatal("decompressed stream past the bound accepted")
		}
	}
}

func TestShortTermFailureRewriteKeepsCachedRecords(t *testing.T) {
	dir, _, failed := shortTermFixture(t)
	kept := historyScanCacheEntry{Size: 1, ModUnixNano: 2, ContentDigest: "sha256:kept", Records: []historyRecord{{ID: "kept-record"}}}
	data, err := encodeHistoryScanCache(historyScanCache{Version: historyScanCacheVersion, Files: map[string]historyScanCacheEntry{"sessions/kept.jsonl": kept}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, historyScanCachePath), data, 0o600); err != nil {
		t.Fatal(err)
	}
	scan := func(ctx context.Context, r io.ReadSeeker, path, rel string) ([]historyRecord, int, []string, bool) {
		if rel == failed {
			return nil, 0, []string{"history records skipped for " + rel + ": deterministic parse failure"}, false
		}
		return scanSessionFileReaderRecords(ctx, r, path, rel)
	}
	if _, err := buildHistoryShortTermLockedContextWithScanner(context.Background(), dir, time.Now(), scan); err != nil {
		t.Fatal(err)
	}
	cache := loadHistoryScanCache(dir)
	if cache.Failures[failed].Reason == "" {
		t.Fatal("failure not persisted")
	}
	if got := cache.Files["sessions/kept.jsonl"]; !reflect.DeepEqual(got, kept) {
		t.Fatalf("failure rewrite lost cached records: %+v", got)
	}
}
