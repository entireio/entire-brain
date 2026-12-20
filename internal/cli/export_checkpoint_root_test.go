package cli

import (
	"maps"
	"strings"
	"testing"
)

// groupByCheckpointRoot must put a path in exactly the group the per-root
// prefix scan it replaced would have: the path starts with "<root>/".
func TestGroupByCheckpointRootMatchesThePrefixRule(t *testing.T) {
	t.Parallel()
	paths := map[string]struct{}{
		"aa/aaaaaaaaaa/metadata.json":   {},
		"aa/aaaaaaaaaa/0/metadata.json": {},
		"aa/aaaaaaaaaa0/metadata.json":  {}, // a longer sibling, not under aa/aaaaaaaaaa
		"aa/aaaaaaaaaa":                 {}, // the root itself as a file
		"a/aaaaaaaaaaa/metadata.json":   {}, // same id characters, different split
		"README.md":                     {},
	}
	groups := groupByCheckpointRoot(paths)
	for _, root := range []string{"aa/aaaaaaaaaa", "aa/aaaaaaaaaa0", "a/aaaaaaaaaaa"} {
		want := map[string]struct{}{}
		for path := range paths {
			if strings.HasPrefix(path, root+"/") {
				want[path] = struct{}{}
			}
		}
		if !maps.Equal(groups[root], want) {
			t.Fatalf("root %s: got %v, want %v", root, groups[root], want)
		}
	}
	if len(groups) != 3 {
		t.Fatalf("unexpected groups: %v", groups)
	}
}
