package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// A checkpoint proves coverage only after all its chunks succeeded, including
// successful runs that found no facts. Store no transcript text.
type distillCheckpoint struct {
	ID     string `json:"id"`
	Parent string `json:"parent,omitempty"`
	Salt   string `json:"salt"`
	Mode   string `json:"mode"`
	Lines  int    `json:"lines"`
	Digest string `json:"digest"`
}

// A pre-upgrade cache has only fingerprints. Reconstruct the exact
// predecessor identity instead of paying for one more full extraction.
// An index, mode or configuration change simply misses.
func (c distillCache) previousCheckpoint(s exportSession, branch string, duplicates map[string]bool, opts distillCommandOptions) distillCheckpoint {
	if opts.force {
		return distillCheckpoint{}
	}
	if cp, ok := c.Checkpoints[s.SessionID]; ok {
		return cp
	}
	if opts.checkpointBacked && s.PreviousCheckpointID != "" {
		s.LatestCheckpoint = s.PreviousCheckpointID
		if _, ok := cachedCheckpointDistill(c, s, branch, duplicates, opts); ok {
			return distillCheckpoint{ID: s.LatestCheckpoint, Mode: opts.transcriptMode, Salt: opts.cacheSalt}
		}
	}
	return distillCheckpoint{}
}

func checkpointChunks(s exportSession, input string, previous distillCheckpoint, opts distillCommandOptions) ([]transcriptChunk, distillCheckpoint) {
	input = strings.TrimRight(input, "\n")
	lines := strings.Split(input, "\n")
	digest := func(n int) string {
		prefix := input
		if n != len(lines) {
			prefix = strings.Join(lines[:n], "\n")
		}
		sum := sha256.Sum256([]byte(prefix))
		return hex.EncodeToString(sum[:])
	}
	current := distillCheckpoint{ID: s.LatestCheckpoint, Salt: opts.cacheSalt, Mode: opts.transcriptMode, Lines: len(lines), Digest: digest(len(lines))}
	start := 0
	offset := s.CheckpointTranscriptStart
	if opts.transcriptMode == "compact" {
		offset = s.CompactTranscriptStart
	}
	if offset > 0 && offset <= len(lines) {
		current.Parent = s.PreviousCheckpointID
	}
	if previous.Salt == current.Salt && previous.Mode == current.Mode {
		// A newest-first pass may see the full successor before its older
		// branchless export. Do not run the parent or roll progress back.
		if current.ID != "" && previous.Parent == current.ID {
			return nil, previous
		}
		// An unchanged prefix works even if the watcher missed a checkpoint,
		// the CLI supplied no offsets, or two commits share one agent turn.
		if previous.Lines > 0 && previous.Lines <= len(lines) && digest(previous.Lines) == previous.Digest {
			start = previous.Lines
		} else if previous.ID != "" && previous.ID == current.Parent {
			// Compaction can rewrite old lines. Trust its boundary only when the
			// immediately preceding checkpoint completed. Otherwise using just the
			// latest slice would silently skip the intervening conversation.
			start = offset
		}
	}
	return chunkLineRange(lines[start:], start, opts.maxChunkBytes, true), current
}
