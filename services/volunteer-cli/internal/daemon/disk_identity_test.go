package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiskUsageCountsIndependentCopies(t *testing.T) {
	root := t.TempDir()
	data := make([]byte, 8<<20)
	for _, name := range []string{"cache", "first", "second"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "weights"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := DirSizeMB(root); err != nil || got != 24 {
		t.Fatalf("three independent copies: %d MiB, %v", got, err)
	}
}

func TestDiskUsageSeparatesEqualSizedLinkedFiles(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"one", "two"} {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, make([]byte, 1<<20), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(path, path+".link"); err != nil {
			t.Skipf("hard links unavailable: %v", err)
		}
	}
	if got, err := DirSizeMB(root); err != nil || got != 2 {
		t.Fatalf("two independent files with a link each: %d MiB, %v", got, err)
	}
}
