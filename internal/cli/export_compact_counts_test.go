package cli

import (
	"slices"
	"strconv"
	"testing"
)

func TestUseCompactTranscriptsReportsSeparateSessionAndMemberCounts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		sessionCompacts []string
		memberCompacts  []string
		wantMode        string
		wantWarnings    []string
	}{
		{
			name:            "same session in multiple checkpoints",
			sessionCompacts: []string{""}, memberCompacts: []string{"", ""},
			wantMode:     "raw",
			wantWarnings: []string{"compact transcripts unavailable for 1 of 1 exported v1 sessions and 2 of 2 checkpoint members; exported raw full.jsonl logs"},
		},
		{
			name:            "selected session missing compact transcript",
			sessionCompacts: []string{"compact", ""}, memberCompacts: []string{"compact", "compact"},
			wantMode:     "raw",
			wantWarnings: []string{"compact transcripts unavailable for 1 of 2 exported v1 sessions and 0 of 2 checkpoint members; exported raw full.jsonl logs"},
		},
		{
			name:            "only an older checkpoint member missing compact transcript",
			sessionCompacts: []string{"compact"}, memberCompacts: []string{"compact", ""},
			wantMode:     "raw",
			wantWarnings: []string{"compact transcripts unavailable for 0 of 1 exported v1 sessions and 1 of 2 checkpoint members; exported raw full.jsonl logs"},
		},
		{
			name:            "all compact transcripts available",
			sessionCompacts: []string{"compact"}, memberCompacts: []string{"compact", "compact"},
			wantMode:     "compact",
			wantWarnings: []string{"exporting compact transcripts directly from complete local checkpoint store union"},
		},
		{
			name:           "no selected sessions",
			memberCompacts: []string{""}, wantMode: "raw",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			selected := make(map[string]selectedSession, len(tt.sessionCompacts))
			for i, compact := range tt.sessionCompacts {
				selected[strconv.Itoa(i)] = selectedSession{SourceTranscriptPath: "raw", CompactTranscriptPath: compact}
			}
			members := make([]sessionCheckpoint, len(tt.memberCompacts))
			for i, compact := range tt.memberCompacts {
				members[i] = sessionCheckpoint{TranscriptPath: "raw", CompactTranscriptPath: compact}
			}

			mode, warnings := useCompactTranscripts(selected, members)
			if mode != tt.wantMode || !slices.Equal(warnings, tt.wantWarnings) {
				t.Fatalf("mode = %q, warnings = %v; want %q, %v", mode, warnings, tt.wantMode, tt.wantWarnings)
			}
			wantPath := "raw"
			if tt.wantMode == "compact" {
				wantPath = "compact"
			}
			for _, session := range selected {
				if session.SourceTranscriptPath != wantPath {
					t.Errorf("session transcript = %q, want %q", session.SourceTranscriptPath, wantPath)
				}
			}
			for _, member := range members {
				if member.TranscriptPath != wantPath {
					t.Errorf("checkpoint member transcript = %q, want %q", member.TranscriptPath, wantPath)
				}
			}
		})
	}
}
