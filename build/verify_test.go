package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// randBytes returns n non-compressible bytes so the packed size stays realistic
// (all-zero payloads would compress to a tiny file and mask size checks).
func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// makeTarGz builds an in-memory gzip tar from name -> content.
func makeTarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, n := range names {
		data := files[n]
		h := &tar.Header{Name: n, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// validAppTgz returns an app.tgz with both server binaries and the UI entry
// points, i.e. what a healthy build produces.
func validAppTgz(t *testing.T) []byte {
	t.Helper()
	return makeTarGz(t, map[string][]byte{
		"server/logmanager-server-amd64": randBytes(t, 10<<20),
		"server/logmanager-server-arm64": randBytes(t, 10<<20),
		"ui/index.html":                  []byte("<html></html>"),
		"ui/config":                      []byte("{}"),
	})
}

// validPkgTgz assembles a structurally complete fpk for the given version.
func validPkgTgz(t *testing.T, version string, appTgz []byte) []byte {
	t.Helper()
	files := map[string][]byte{
		"app.tgz":  appTgz,
		"manifest": []byte("appname = logmanager\nversion = " + version + "\n"),
	}
	for _, n := range requiredPkgEntries {
		if _, ok := files[n]; ok {
			continue
		}
		files[n] = []byte("x")
	}
	return makeTarGz(t, files)
}

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "logmanager.fpk")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVerifyPackageAcceptsCompletePackage(t *testing.T) {
	p := writeTemp(t, validPkgTgz(t, "0.8.1-15", validAppTgz(t)))
	if err := verifyPackage(p, "0.8.1-15"); err != nil {
		t.Fatalf("complete package must pass verification: %v", err)
	}
}

// fnpack 在临时目录不可用时会写出 32 字节的空 gzip；这正是线上事故的形态，
// 必须被识别为空包而不是“打包成功”。
func TestVerifyPackageRejectsEmptyArchive(t *testing.T) {
	empty := makeTarGz(t, nil)
	if len(empty) > 64 {
		t.Fatalf("precondition: empty archive should be tiny, got %d bytes", len(empty))
	}
	err := verifyPackage(writeTemp(t, empty), "0.8.1-15")
	if err == nil || !strings.Contains(err.Error(), "空包") {
		t.Fatalf("empty archive must be rejected as 空包, got: %v", err)
	}
}

func TestVerifyPackageRejectsMissingEntry(t *testing.T) {
	appTgz := validAppTgz(t)
	files := map[string][]byte{
		"app.tgz":  appTgz,
		"manifest": []byte("version = 0.8.1-15\n"),
	}
	for _, n := range requiredPkgEntries {
		if n == "wizard/install" || n == "app.tgz" || n == "manifest" {
			continue
		}
		files[n] = []byte("x")
	}
	err := verifyPackage(writeTemp(t, makeTarGz(t, files)), "0.8.1-15")
	if err == nil || !strings.Contains(err.Error(), "wizard/install") {
		t.Fatalf("missing entry must be reported, got: %v", err)
	}
}

func TestVerifyPackageRejectsVersionMismatch(t *testing.T) {
	p := writeTemp(t, validPkgTgz(t, "0.8.1-14", validAppTgz(t)))
	err := verifyPackage(p, "0.8.1-15")
	if err == nil || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("version mismatch must be reported, got: %v", err)
	}
}

func TestVerifyPackageRejectsMissingServerBinaries(t *testing.T) {
	// 结构完整但 app.tgz 里没有真正的服务端二进制：只剩 UI。
	appTgz := makeTarGz(t, map[string][]byte{
		"server/logmanager-server-amd64": []byte("stub"),
		"server/logmanager-server-arm64": []byte("stub"),
		"ui/index.html":                  []byte("<html></html>"),
		"ui/config":                      []byte("{}"),
	})
	files := map[string][]byte{
		"app.tgz":      appTgz,
		"manifest":     []byte("version = 0.8.1-15\n"),
		"ICON_256.PNG": randBytes(t, 2<<20), // 只用于把包体积顶过最小阈值
	}
	for _, n := range requiredPkgEntries {
		if _, ok := files[n]; !ok {
			files[n] = []byte("x")
		}
	}
	err := verifyPackage(writeTemp(t, makeTarGz(t, files)), "0.8.1-15")
	if err == nil || !strings.Contains(err.Error(), "app.tgz") {
		t.Fatalf("stub binaries must be rejected, got: %v", err)
	}
}
