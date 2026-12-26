package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
)

func TestExplicitEnrollment(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadMarker(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing marker: %v", err)
	}
	if _, err := Open(config.Root{Path: dir, Marker: "missing"}); !errors.Is(err, ErrUnenrolled) {
		t.Fatalf("ordinary startup: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("discovery changed the directory")
	}
	marker, err := Enroll(dir)
	if err != nil || len(marker) < 20 {
		t.Fatalf("enrollment: %v", err)
	}
	other, err := Enroll(t.TempDir())
	if err != nil || other == marker {
		t.Fatalf("independent enrollment: %v", err)
	}
	if _, err := Enroll(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate: %v", err)
	}
	value, err := ReadMarker(dir)
	if err != nil || value != marker {
		t.Fatalf("readback: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, MarkerName))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("marker is not private")
	}
	root, err := Open(config.Root{Path: dir, Marker: marker})
	if err != nil {
		t.Fatal(err)
	}
	root.Close()
}

func TestEnrollmentBoundary(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.MkdirAll(filepath.Join(real, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "/", "relative", "."} {
		if _, err := openRootDirectory(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid root path %q: %v", bad, err)
		}
	}
	for _, bad := range []string{alias, filepath.Join(alias, "child"), alias + "/../real", filepath.Join(dir, "absent")} {
		if _, err := Enroll(bad); err == nil {
			t.Fatalf("created marker through %q", bad)
		}
		if _, err := ReadMarker(bad); err == nil {
			t.Fatalf("read marker through %q", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(real, MarkerName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("link target was modified")
	}
}

func TestEnrollmentRefusesSpecialFilesAndLinks(t *testing.T) {
	target := filepath.Join(t.TempDir(), "unrelated")
	if err := os.WriteFile(target, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		create func(string) error
	}{
		{"directory", func(p string) error { return os.Mkdir(p, 0700) }},
		{"FIFO", func(p string) error { return unix.Mkfifo(p, 0600) }},
		{"symlink", func(p string) error { return os.Symlink(target, p) }},
		{"hardlink", func(p string) error { return os.Link(target, p) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := tc.create(filepath.Join(dir, MarkerName)); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadMarker(dir); err == nil {
				t.Fatal("adopted a special file or link")
			}
			if _, err := Enroll(dir); err == nil {
				t.Fatal("overwrote an existing name")
			}
		})
	}
	if value, err := os.ReadFile(target); err != nil || string(value) != "untouched" {
		t.Fatal("link target changed")
	}
}

func TestMarkerContents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, MarkerName)
	maximum := strings.Repeat("a", 128)
	for _, value := range []string{"", "\t  \n", "a\nb", "a\rb", "x\x00", "\xff", maximum + "x", maximum + "x\r\n", strings.Repeat("a", 65536)} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadMarker(dir); !errors.Is(err, ErrWrongMarker) {
			t.Fatalf("unexpected result for invalid marker (%d bytes): %v", len(value), err)
		}
	}
	for _, suffix := range []string{"", "\n", "\r\n"} {
		if err := os.WriteFile(path, []byte(maximum+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		if value, err := ReadMarker(dir); err != nil || value != maximum {
			t.Fatalf("valid marker: %v", err)
		}
	}
}

func TestEnrollmentRace(t *testing.T) {
	dir := t.TempDir()
	type result struct {
		value string
		err   error
	}
	const attempts = 16
	results := make(chan result, attempts)
	for range attempts {
		go func() {
			value, err := Enroll(dir)
			results <- result{value, err}
		}()
	}
	var winner string
	for range attempts {
		got := <-results
		if errors.Is(got.err, os.ErrExist) {
			continue
		}
		if got.err != nil || winner != "" {
			t.Fatalf("expected one exclusive creator: %v", got.err)
		}
		winner = got.value
	}
	if value, err := ReadMarker(dir); err != nil || value == "" || value != winner {
		t.Fatalf("wrong winner: %v", err)
	}
}
