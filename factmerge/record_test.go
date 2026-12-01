package factmerge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAnchorAddedAtOmittedWhenZero(t *testing.T) {
	plain, err := json.Marshal(Anchor{SessionID: "s", CheckpointID: "cp"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "added_at") {
		t.Fatalf("zero AddedAt serialized: %s", plain)
	}
	stamped, err := json.Marshal(Anchor{SessionID: "s", AddedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stamped), `"added_at":"2026-12-01T00:00:00Z"`) {
		t.Fatalf("AddedAt lost: %s", stamped)
	}
}
