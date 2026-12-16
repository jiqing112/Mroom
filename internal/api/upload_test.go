package api

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mrome/internal/config"
	"mrome/internal/util"
)

// The router hands {id} path values over URL-decoded, so an id may carry "/",
// ".." or any other payload. Only server-minted hex ids may reach the
// filesystem below the uploads dir.
func TestValidUploadID(t *testing.T) {
	good := []string{util.RandomHex(12), "ABCDEF0123456789", "00"}
	for _, id := range good {
		if !validUploadID(id) {
			t.Fatalf("validUploadID(%q) = false, want true", id)
		}
	}
	bad := []string{
		"",
		"../../evil",
		"..%2Fevil",
		"a/b",
		`a\b`,
		"id.json",
		"id part",
		"id+extra",
		"ümlaut",
		strings.Repeat("a", 65),
	}
	for _, id := range bad {
		if validUploadID(id) {
			t.Fatalf("validUploadID(%q) = true, want false", id)
		}
	}
}

// A traversal id must be rejected before any path is joined, even when a file
// by that name exists outside the uploads dir.
func TestLoadUploadRejectsTraversal(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "secret.json")
	if err := os.WriteFile(victim, []byte(`{"filename":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	uploads := filepath.Join(outside, "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Server{Cfg: config.Config{UploadsDir: uploads}}
	rel, _ := filepath.Rel(uploads, victim) // "../secret"
	if _, err := s.loadUpload(filepath.ToSlash(rel)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loadUpload(traversal) err = %v, want ErrNotExist", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("victim file disturbed: %v", err)
	}
}

// Abandoned sessions (closed tab, restart mid-upload) must be swept instead of
// accumulating .part files forever; fresh sessions must survive.
func TestSweepStaleUploads(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-25 * time.Hour)
	fresh := time.Now().Add(-1 * time.Hour)
	for _, name := range []string{"aaaa.json", "aaaa.part", "bbbb.json", "cccc.json", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Chtimes(filepath.Join(dir, "aaaa.json"), old, old)
	os.Chtimes(filepath.Join(dir, "aaaa.part"), old, old)
	os.Chtimes(filepath.Join(dir, "bbbb.json"), old, old) // stale json
	os.Chtimes(filepath.Join(dir, "cccc.json"), fresh, fresh)

	s := &Server{Cfg: config.Config{UploadsDir: dir}}
	s.sweepStaleUploads()

	for _, name := range []string{"aaaa.json", "aaaa.part", "bbbb.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s should have been swept", name)
		}
	}
	for _, name := range []string{"cccc.json", "keep.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s should have survived: %v", name, err)
		}
	}
}
