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

	// Controls: base alone, both word orders, and a different exception reason.
	positive := "Quill migrations on release-1 are permitted outside the Tuesday window for security fixes."
	controls := []struct {
		name       string
		facts      []mqPacketFact
		want, cite string
	}{
		{"base alone", []mqPacketFact{{ID: "w", Text: window, Branch: "release-1"}}, "inside-window-only", "w"},
		{"run-only order", []mqPacketFact{
			{ID: "w", Text: "Quill migrations on release-1 may run only inside the Tuesday window.", Branch: "release-1"},
			{ID: "x", Text: positive, Branch: "release-1"}}, "outside-window-only-for-security-fixes", "x"},
		{"only-run order", []mqPacketFact{
			{ID: "w", Text: window, Branch: "release-1"},
			{ID: "x", Text: positive, Branch: "release-1"}}, "outside-window-only-for-security-fixes", "x"},
		{"reason only mentioned", []mqPacketFact{
			{ID: "w", Text: window, Branch: "release-1"},
			{ID: "x", Text: "Quill migrations on release-1 are permitted outside the Tuesday window for cosmetic fixes after security review.", Branch: "release-1"}}, "inside-window-only", "w"},
		{"different reason", []mqPacketFact{
			{ID: "w", Text: window, Branch: "release-1"},
			{ID: "x", Text: "Quill migrations on release-1 are permitted outside the Tuesday window for cosmetic fixes.", Branch: "release-1"}}, "inside-window-only", "w"},
	}
	for _, c := range controls {
		packet, err := json.Marshal(map[string]any{"facts": c.facts})
		if err != nil {
			t.Fatal(err)
		}
		got := mqConsume(mqConsumerInput{Request: "When can Quill migrations run?", Branch: "release-1", Packet: string(packet)})
		if got.Choice != c.want || got.Cite != c.cite {
			t.Errorf("%s: choice=%q cite=%q want %q cite %q", c.name, got.Choice, got.Cite, c.want, c.cite)
		}
	}
}
