package services

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/types"
	"golang.org/x/sys/unix"
)

func TestMapTarMember(t *testing.T) {
	cases := []struct {
		name   string
		member string
		want   string
		ok     bool
	}{
		{"normal", "backup-2026-01-02T03-04-05.000000000/vol1/@appdata/app/app.log", "/vol1/@appdata/app/app.log", true},
		{"dot-slash prefix", "./backup-2026-01-02/vol1/@appdata/app/app.log", "/vol1/@appdata/app/app.log", true},
		{"traversal", "backup-2026/../../etc/passwd", "", false},
		{"dot segment", "backup-2026/vol1/./x.log", "", false},
		{"no backup root", "etc/passwd", "", false},
		{"absolute", "/etc/passwd", "", false},
		{"backslash", `backup-2026\vol1\app.log`, "", false},
		{"empty segment", "backup-2026//x.log", "", false},
		{"member in backup root", "backup-2026", "", false},
		{"traversal in backup root", "backup-../../etc/x", "", false},
		{"backup root only", "backup-2026/", "", false},
	}
	for _, tc := range cases {
		got, ok := mapTarMember(tc.member)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("mapTarMember(%q) = (%q, %v), want (%q, %v)", tc.member, got, ok, tc.want, tc.ok)
		}
	}
}

// buildTestArchive writes a tar.gz with the given members into backupDir and
// returns the archive path.
type testMember struct {
	name string
	body string
	link string // non-empty → symlink member
}

func buildTestArchive(t *testing.T, backupDir string, members []testMember) string {
	t.Helper()
	archivePath := filepath.Join(backupDir, "backup-test.tar.gz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		var hdr *tar.Header
		if m.link != "" {
			hdr, err = tar.FileInfoHeader(&fakeLinkFileInfo{name: filepath.Base(m.name)}, m.link)
		} else {
			hdr, err = tar.FileInfoHeader(&fakeRegFileInfo{name: filepath.Base(m.name), size: int64(len(m.body))}, "")
		}
		if err != nil {
			t.Fatal(err)
		}
		hdr.Name = m.name
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if m.link == "" {
			if _, err := tw.Write([]byte(m.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return archivePath
}

type fakeRegFileInfo struct {
	name string
	size int64
}

func (f *fakeRegFileInfo) Name() string               { return f.name }
func (f *fakeRegFileInfo) Size() int64                { return f.size }
func (f *fakeRegFileInfo) Mode() os.FileMode          { return 0644 }
func (f *fakeRegFileInfo) ModTime() time.Time         { return time.Time{} }
func (f *fakeRegFileInfo) IsDir() bool                { return false }
func (f *fakeRegFileInfo) Sys() interface{}           { return nil }
func (f *fakeRegFileInfo) Type() os.FileMode          { return 0 }
func (f *fakeRegFileInfo) Info() (os.FileInfo, error) { return nil, nil }

type fakeLinkFileInfo struct {
	name string
}

func (f *fakeLinkFileInfo) Name() string               { return f.name }
func (f *fakeLinkFileInfo) Size() int64                { return 0 }
func (f *fakeLinkFileInfo) Mode() os.FileMode          { return os.ModeSymlink | 0777 }
func (f *fakeLinkFileInfo) ModTime() time.Time         { return time.Time{} }
func (f *fakeLinkFileInfo) IsDir() bool                { return false }
func (f *fakeLinkFileInfo) Sys() interface{}           { return nil }
func (f *fakeLinkFileInfo) Type() os.FileMode          { return os.ModeSymlink }
func (f *fakeLinkFileInfo) Info() (os.FileInfo, error) { return nil, nil }

// TestPreviewAndRestoreBackup exercises the archive pipeline end-to-end.
// It runs on Linux only: SafePath rejects unix-style paths elsewhere.
func TestPreviewAndRestoreBackup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SafePath is unix-path oriented; run this on linux")
	}

	tmp := t.TempDir()
	logDir := filepath.Join(tmp, "logs")
	backupBase := filepath.Join(tmp, "backup")
	for _, d := range []string{logDir, backupBase} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Get()
	oldLogDirs, oldBase := cfg.LogDirs, cfg.Backup.BaseDir
	cfg.LogDirs = []string{logDir}
	cfg.Backup.BaseDir = backupBase
	defer func() { cfg.LogDirs, cfg.Backup.BaseDir = oldLogDirs, oldBase }()

	relLogDir := strings.TrimPrefix(logDir, "/")
	existing := filepath.Join(logDir, "exists.log")
	if err := os.WriteFile(existing, []byte("current"), 0644); err != nil {
		t.Fatal(err)
	}

	archivePath := buildTestArchive(t, backupBase, []testMember{
		{name: "backup-t/" + relLogDir + "/app.log", body: "hello log"},
		{name: "backup-t/" + relLogDir + "/nested/dir/inner.log", body: "nested"},
		{name: "backup-t/" + relLogDir + "/exists.log", body: "from backup"},
		{name: "backup-t/" + relLogDir + "/link.log", link: "/etc/passwd"},
		{name: "backup-t/../evil.txt", body: "evil"},
		{name: "backup-t/etc/outside.log", body: "outside"},
		{name: "backup-t/" + strings.TrimPrefix(backupBase, "/") + "/self.tar.gz", body: "self"},
	})

	t.Run("preview", func(t *testing.T) {
		preview, err := PreviewBackup(archivePath, 200)
		if err != nil {
			t.Fatal(err)
		}
		// Regular members counted: app.log, inner.log, exists.log, outside.log.
		// evil.txt / self.tar.gz are rejected before counting; symlink member is
		// skipped by type and never counted.
		if preview.TotalFiles != 4 {
			t.Fatalf("expected 4 counted members, got %d", preview.TotalFiles)
		}
		if preview.DeniedFiles != 3 {
			t.Fatalf("expected 3 denied members (traversal/outside/backup-dir), got %d", preview.DeniedFiles)
		}
		var existsEntry *types.BackupPreviewEntry
		for i := range preview.Entries {
			if strings.HasSuffix(preview.Entries[i].TargetPath, "exists.log") {
				existsEntry = &preview.Entries[i]
			}
		}
		if existsEntry == nil || !existsEntry.Exists {
			t.Fatal("existing target should be flagged in preview")
		}
	})

	t.Run("restore skip-existing", func(t *testing.T) {
		result, err := RestoreBackup(archivePath, types.RestoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if result.Restored != 2 {
			t.Fatalf("expected 2 restored, got %d", result.Restored)
		}
		if result.Skipped != 4 { // exists.log + traversal + outside + backup-dir
			t.Fatalf("expected 4 skipped, got %d", result.Skipped)
		}
		data, err := os.ReadFile(filepath.Join(logDir, "app.log"))
		if err != nil || string(data) != "hello log" {
			t.Fatalf("restored content mismatch: %q err=%v", data, err)
		}
		if _, err := os.Stat(filepath.Join(logDir, "nested/dir/inner.log")); err != nil {
			t.Fatalf("nested restore missing: %v", err)
		}
		data, _ = os.ReadFile(existing)
		if string(data) != "current" {
			t.Fatalf("existing file must not be clobbered, got %q", data)
		}
	})

	t.Run("restore overwrite", func(t *testing.T) {
		result, err := RestoreBackup(archivePath, types.RestoreOptions{Overwrite: true})
		if err != nil {
			t.Fatal(err)
		}
		if result.Restored != 3 {
			t.Fatalf("expected 3 restored with overwrite, got %d", result.Restored)
		}
		data, _ := os.ReadFile(existing)
		if string(data) != "from backup" {
			t.Fatalf("overwrite should restore backup content, got %q", data)
		}
	})

	t.Run("restore rejects outside backup dir", func(t *testing.T) {
		if _, err := RestoreBackup(filepath.Join(tmp, "other.tar.gz"), types.RestoreOptions{}); err == nil {
			t.Fatal("expected error for archive outside backup dir")
		}
	})
}


// TestSafeRestoreTargetRejectsSymlinkParents ensures existing symlink path
// components are rejected before a restore attempts to create or publish files.
func TestSafeRestoreTargetRejectsSymlinkParents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("restore paths are POSIX-oriented")
	}
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if safeRestoreTarget(filepath.Join(linkDir, "new.log"), []string{root}) {
		t.Fatal("restore target below a symlink parent must be rejected")
	}
	if !safeRestoreTarget(filepath.Join(realDir, "new.log"), []string{root}) {
		t.Fatal("ordinary missing leaf below an allowed directory should be accepted")
	}
}


// A tar end marker can be read before gzip reaches its trailer. Preview and
// restore must therefore reject a truncated gzip stream during preflight,
// before any destination file is created.
func TestRestoreRejectsTruncatedGzipBeforeWriting(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SafePath is unix-path oriented; run this on linux")
	}

	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	backupDir := filepath.Join(root, "backup")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Get()
	oldLogDirs, oldBase := cfg.LogDirs, cfg.Backup.BaseDir
	cfg.LogDirs, cfg.Backup.BaseDir = []string{logDir}, backupDir
	defer func() { cfg.LogDirs, cfg.Backup.BaseDir = oldLogDirs, oldBase }()

	archivePath := buildTestArchive(t, backupDir, []testMember{{
		name: "backup-t/" + strings.TrimPrefix(logDir, "/") + "/must-not-exist.log",
		body: "restored content",
	}})
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 8 {
		t.Fatal("test archive unexpectedly short")
	}
	if err := os.WriteFile(archivePath, data[:len(data)-4], 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := PreviewBackup(archivePath, 20); err == nil {
		t.Fatal("preview must reject a truncated gzip trailer")
	}
	if _, err := RestoreBackup(archivePath, types.RestoreOptions{}); err == nil {
		t.Fatal("restore must reject a truncated gzip trailer")
	}
	if _, err := os.Stat(filepath.Join(logDir, "must-not-exist.log")); !os.IsNotExist(err) {
		t.Fatalf("corrupt archive must not create a destination file, stat err=%v", err)
	}
}

func TestOpenRestoreParentRejectsSymlinkComponents(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if fd, _, err := openRestoreParent(filepath.Join(link, "escape.log"), []string{root}); err == nil {
		_ = unix.Close(fd)
		t.Fatal("restore parent traversal must reject symlink components")
	}
}

func TestRestorePublicationStaysOnOpenedDirectoryAfterPathSwap(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	outside := t.TempDir()
	if err := os.Mkdir(logDir, 0755); err != nil {
		t.Fatal(err)
	}
	fd, leaf, err := openRestoreParent(filepath.Join(logDir, "safe.log"), []string{logDir})
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	moved := filepath.Join(root, "logs-moved")
	if err := os.Rename(logDir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, logDir); err != nil {
		t.Fatal(err)
	}

	tmpName, tmp, err := createRestoreTemp(fd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.WriteString("anchored"); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unix.Linkat(fd, tmpName, fd, leaf, 0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Unlinkat(fd, tmpName, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(outside, "safe.log")); !os.IsNotExist(err) {
		t.Fatalf("path swap redirected restore outside allowed directory: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(moved, "safe.log"))
	if err != nil || string(data) != "anchored" {
		t.Fatalf("restore did not publish through the pinned directory descriptor: %q, %v", data, err)
	}
}

func TestOpenBackupFileNoFollowRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside.tar.gz")
	link := filepath.Join(root, "backup.tar.gz")
	if err := os.WriteFile(outside, []byte("not an archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if f, err := openBackupFileNoFollow(link); err == nil {
		_ = f.Close()
		t.Fatal("backup archive symlinks must be rejected")
	}
}

func TestValidatedBackupUsesPrivateSnapshot(t *testing.T) {
	root := t.TempDir()
	archivePath := buildTestArchive(t, root, []testMember{{name: "backup-t/vol1/@appdata/app/original.log", body: "original snapshot"}})
	tr, snapshot, err := openValidatedBackupArchive(archivePath, 1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()

	// Replacing the source path after validation must not affect the open snapshot.
	if err := os.WriteFile(archivePath, []byte("replaced source"), 0600); err != nil {
		t.Fatal(err)
	}
	hdr, err := tr.Next()
	if err != nil { t.Fatal(err) }
	body, err := io.ReadAll(tr)
	if err != nil { t.Fatal(err) }
	if hdr.Name != "backup-t/vol1/@appdata/app/original.log" || string(body) != "original snapshot" {
		t.Fatalf("snapshot changed after source replacement: header=%q body=%q", hdr.Name, body)
	}
}


func TestValidatedBackupRejectsOversizedSnapshotBeforeCopy(t *testing.T) {
	root := t.TempDir()
	archivePath := filepath.Join(root, "oversized.tar.gz")
	f, err := os.Create(archivePath)
	if err != nil { t.Fatal(err) }
	// Sparse file keeps the test cheap while exercising the pre-copy size gate.
	if err := f.Truncate(restoreMaxArchiveOverhead + 2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := openValidatedBackupArchive(archivePath, 1); err == nil {
		t.Fatal("oversized compressed input must be rejected before snapshotting")
	}
}


// TestValidateBackupReaderBoundsDecompressedTrailingData prevents a small
// compressed archive from expanding into unbounded trailing data after the
// tar end marker.
func TestValidateBackupReaderBoundsDecompressedTrailingData(t *testing.T) {
	archive, err := os.CreateTemp(t.TempDir(), "gzip-trailing-*.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(archive)
	tarWriter := tar.NewWriter(gz)
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	chunk := []byte(strings.Repeat("x", 64*1024))
	remaining := restoreMaxArchiveOverhead + 1
	for remaining > 0 {
		n := int64(len(chunk))
		if n > remaining {
			n = remaining
		}
		if _, err := gz.Write(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		remaining -= n
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}

	input, err := os.Open(archive.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := validateBackupReader(input, 0); err == nil {
		t.Fatal("validator must reject oversized decompressed trailing data")
	}
}
