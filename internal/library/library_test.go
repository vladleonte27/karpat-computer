package library

import (
	"testing"
)

func TestLibraryListAndPathTraversalProtection(t *testing.T) {
	idx, err := NewIndexer(t.TempDir())
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	_, err = idx.SaveBytes("shots/home.jpg", []byte("jpeg"))
	if err != nil {
		t.Fatalf("SaveBytes: %v", err)
	}
	_, err = idx.SaveBytes("reports/audit.md", []byte("# Report"))
	if err != nil {
		t.Fatalf("SaveBytes: %v", err)
	}

	all, err := idx.List("all", "")
	if err != nil || len(all) != 2 {
		t.Fatalf("expected 2 artifacts, got %d err=%v", len(all), err)
	}
	media, _ := idx.List("media", "")
	if len(media) != 1 || media[0].Name != "home.jpg" {
		t.Fatalf("expected 1 media artifact, got %+v", media)
	}
	if _, err := idx.ResolveSafe("../../etc/passwd"); err == nil {
		t.Fatalf("expected path traversal to be blocked!")
	}
	if _, err := idx.ResolveSafe("shots/home.jpg"); err != nil {
		t.Fatalf("expected valid path to resolve, got %v", err)
	}
}
