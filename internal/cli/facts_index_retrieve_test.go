package cli

import "testing"

func TestFactIndexRuntimeUnifiedRetrieval(t *testing.T) {
	t.Parallel()
	for _, surface := range []string{"query", "search"} {
		t.Run(surface, func(t *testing.T) { t.Parallel(); assertFactIndexRuntimeSurface(t, surface) })
	}
}
