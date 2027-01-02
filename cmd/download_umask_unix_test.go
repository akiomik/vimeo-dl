//go:build darwin || linux

package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPublishFilesCopyFailureCleansUp(t *testing.T) {
	directory := t.TempDir()
	// Reading a directory fails after the fallback has exclusively created
	// the destination, exercising its partial-file cleanup path.
	stagedDirectory := filepath.Join(directory, "staged")
	if err := os.Mkdir(stagedDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(directory, "published.mp4")
	if err := publishFilesWithLink(unsupportedLink, stagedFile{stagedDirectory, final}); err == nil {
		t.Fatal("expected the fallback copy to fail")
	}
	if _, err := os.Stat(final); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial output remains: %v", err)
	}
}

func TestRunDownloadKeepsPrivatePermissionsWithRestrictiveUmask(t *testing.T) {
	server, _ := serveMP4(t, testTrack("video"), testTrack("audio"))
	directory := t.TempDir()
	previousUmask := syscall.Umask(0077)
	defer syscall.Umask(previousUmask)

	for _, tc := range []struct {
		name     string
		change   func(*downloadOptions)
		fileEnds []string
	}{
		{"separate", nil, []string{"-video.mp4", "-audio.mp4"}},
		{"combined", combine, []string{".mp4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := filepath.Join(directory, tc.name)
			if err := server.download(base, io.Discard, tc.change); err != nil {
				t.Fatal(err)
			}
			for _, suffix := range tc.fileEnds {
				info, err := os.Stat(base + suffix)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != 0600 {
					t.Fatalf("output permission = %04o, want 0600", got)
				}
			}
		})
	}
}

func TestCreatePrivateDoesNotFollowLinks(t *testing.T) {
	directory := t.TempDir()
	other, path := filepath.Join(directory, "other"), filepath.Join(directory, "combined.mp4")
	if err := os.WriteFile(other, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	file, err := createPrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	assertFile(t, other, "keep")
	assertFile(t, path, "")
}
