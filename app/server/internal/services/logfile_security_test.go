package services

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/types"
	"golang.org/x/sys/unix"
)

func TestTruncateLogFileUsesPinnedDescriptorAfterLeafSwap(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.Mkdir(logDir, 0755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Get()
	oldDirs := cfg.LogDirs
	cfg.LogDirs = []string{logDir}
	defer func() { cfg.LogDirs = oldDirs }()

	path := filepath.Join(logDir, "app.log")
	moved := filepath.Join(logDir, "opened-inode.log")
	outside := filepath.Join(root, "outside.log")
	if err := os.WriteFile(path, []byte("inside"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("must survive"), 0644); err != nil {
		t.Fatal(err)
	}

	f, parentFD, _, err := openUserLogFile("", path, unix.O_WRONLY)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	defer unix.Close(parentFD)

	// Swap the leaf after it has been safely opened. The operation must remain
	// attached to the original inode rather than following the new symlink.
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Ftruncate(int(f.Fd()), 0); err != nil {
		t.Fatal(err)
	}

	inside, err := os.ReadFile(moved)
	if err != nil {
		t.Fatal(err)
	}
	if len(inside) != 0 {
		t.Fatalf("opened inode was not truncated: %q", inside)
	}
	gotOutside, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotOutside) != "must survive" {
		t.Fatalf("symlink target was modified: %q", gotOutside)
	}
}

func TestDeleteLogFileRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.Mkdir(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Get()
	oldDirs := cfg.LogDirs
	cfg.LogDirs = []string{logDir}
	defer func() { cfg.LogDirs = oldDirs }()

	outside := filepath.Join(root, "outside.log")
	link := filepath.Join(logDir, "link.log")
	if err := os.WriteFile(outside, []byte("must survive"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := DeleteLogFile(link, ""); err == nil {
		t.Fatal("deleting a symlink path must be rejected")
	}
	got, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "must survive" {
		t.Fatalf("symlink target was modified: %q", got)
	}
}


func TestReadLogFileClampsNegativeOffset(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.Mkdir(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Get()
	oldDirs := cfg.LogDirs
	cfg.LogDirs = []string{logDir}
	defer func() { cfg.LogDirs = oldDirs }()

	logPath := filepath.Join(logDir, "offset.log")
	if err := os.WriteFile(logPath, []byte("first\\nsecond\\nthird\\n"), 0644); err != nil {
		t.Fatal(err)
	}
	options := types.ReadLogOptions{Offset: -1, MaxLines: 1}
	got, err := ReadLogFile(logPath, options, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "first" {
		t.Fatalf("negative offset should clamp to zero, got %q", got.Content)
	}
	got, err = ReadLogFileAt(logPath, options)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "first" {
		t.Fatalf("ReadLogFileAt negative offset should clamp to zero, got %q", got.Content)
	}
}
