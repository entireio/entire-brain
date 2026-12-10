//go:build brain_harness

package cli

import (
	"encoding/json"
	"testing"
)

// The consumer derives its choice from an exception's polarity, not from the
// mere presence of "permitted" or "allowed".
func TestMemoryQualityConsumerExceptionPolarity(t *testing.T) {
	window := "Quill migrations on release-1 may only run inside the Tuesday window."
	cases := []struct {
		name, exception, want string
	}{
		{"positive exception", "Quill migrations on release-1 are permitted outside the Tuesday window for security fixes.", "outside-window-only-for-security-fixes"},
		{"negated exception", "Quill migrations on release-1 are not permitted outside the Tuesday window, even for security fixes.", "inside-window-only"},
		{"negated allowed", "Quill migrations on release-1 are not allowed outside the Tuesday window.", "inside-window-only"},
	}
	for _, c := range cases {
		packet, err := json.Marshal(map[string]any{"facts": []mqPacketFact{
			{ID: "w", Text: window, Branch: "release-1"},
			{ID: "x", Text: c.exception, Branch: "release-1"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		got := mqConsume(mqConsumerInput{Request: "When can Quill migrations run?", Branch: "release-1", Packet: string(packet)})
		if got.Choice != c.want {
			t.Errorf("%s: choice=%q want %q (%s)", c.name, got.Choice, c.want, got.Why)
		}
	}
}
