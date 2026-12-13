package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// saveTempEnv restores TEMP/TMP/GOTMPDIR after a test that calls prepareTempDirs.
func saveTempEnv(t *testing.T) {
	t.Helper()
	saved := map[string]string{}
	for _, k := range []string{"TEMP", "TMP", "GOTMPDIR"} {
		saved[k] = os.Getenv(k)
	}
	t.Cleanup(func() {
		for k, v := range saved {
			_ = os.Setenv(k, v)
		}
	})
}

func TestPrepareTempDirsPinsProjectLocalDirs(t *testing.T) {
	saveTempEnv(t)
	proj := t.TempDir()
	buildDir := filepath.Join(proj, ".local-build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}

	layout, err := prepareTempDirs(proj, buildDir, "")
	if err != nil {
		t.Fatalf("prepareTempDirs: %v", err)
	}
	wantRoot := filepath.Join(proj, ".tmp-build")
	if layout.Root != wantRoot {
		t.Errorf("root = %q, want %q", layout.Root, wantRoot)
	}
	for _, d := range []string{layout.Temp, layout.GoTmp} {
		if info, err := os.Stat(d); err != nil || !info.IsDir() {
			t.Errorf("temp dir %q not created: %v", d, err)
		}
	}
	if got := os.Getenv("TEMP"); got != layout.Temp {
		t.Errorf("TEMP = %q, want %q", got, layout.Temp)
	}
	if got := os.Getenv("GOTMPDIR"); got != layout.GoTmp {
		t.Errorf("GOTMPDIR = %q, want %q", got, layout.GoTmp)
	}
}

// 临时目录放进打包源会让 fnpack 递归自我复制，必须在构建前就拒绝。
func TestPrepareTempDirsRejectsDirInsideBuildSource(t *testing.T) {
	saveTempEnv(t)
	proj := t.TempDir()
	buildDir := filepath.Join(proj, ".local-build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := prepareTempDirs(proj, buildDir, filepath.Join(buildDir, "tmp"))
	if err == nil || !strings.Contains(err.Error(), "递归") {
		t.Fatalf("want recursion error, got: %v", err)
	}
}

// 临时目录是打包源的祖先时，复制打包源会把临时目录一起卷进去。
func TestAssertOutsideBuildSourceRejectsAncestor(t *testing.T) {
	saveTempEnv(t)
	proj := t.TempDir()
	buildDir := filepath.Join(proj, ".local-build")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}

	err := assertOutsideBuildSource(proj, buildDir, "TEMP")
	if err == nil || !strings.Contains(err.Error(), "上级") {
		t.Fatalf("want ancestor error, got: %v", err)
	}
	if err := assertOutsideBuildSource(filepath.Join(proj, "ok"), buildDir, "TEMP"); err != nil {
		t.Fatalf("sibling dir must be accepted: %v", err)
	}
}

func TestCleanStaleBuildDirs(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"fnpack.build-123", "go-build456", "keep.me"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if n := cleanStaleBuildDirs(dir); n != 2 {
		t.Errorf("cleaned %d entries, want 2", n)
	}
	for _, gone := range []string{"fnpack.build-123", "go-build456"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s should be removed", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "keep.me")); err != nil {
		t.Errorf("unrelated entry must be kept: %v", err)
	}
}
