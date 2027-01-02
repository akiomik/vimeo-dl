package cmd

import (
	"bytes"
	"os/exec"
	"testing"
)

// Players by Apple have rules of their own for the start of AAC, so agreeing
// with FFmpeg is not enough.
func TestCommandOutputPlaysWithAVFoundation(t *testing.T) {
	file := combineWithCommand(t, testTrack("vimeo-video"), testTrack("vimeo-audio"))
	process := exec.CommandContext(t.Context(), "swift", "testdata/play.swift", file)
	var messages bytes.Buffer
	process.Stderr = &messages
	output, err := process.Output()
	if want := "playable true\nvide 23 completed\nsoun 44928 completed\n"; err != nil || string(output) != want {
		t.Fatalf("%v: %s%s\nwant:\n%s", err, messages.String(), output, want)
	}
}
