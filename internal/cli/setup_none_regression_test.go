package cli

import "testing"

func TestSetupDisabledAgentRemainsDisabledInDaemon(t *testing.T) {
	opts := defaultSetupOptions()
	opts.agent = "none"
	w := daemonWatchOptions(t, opts)
	if w.SeedAgent != "none" {
		t.Fatalf("disabled agent enabled synthesis: %+v", w)
	}
}
