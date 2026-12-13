package services

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/utils"
)

// grepTestRoot 返回一个 utils.SafePath 认可的测试语料根目录。
//
// utils.SafePath 要求路径以 "/" 开头（真机语义就是 /vol1/... 这类绝对路径），
// 而 Windows 开发机的 t.TempDir() 形如 C:\Users\...\Temp，会被直接判空，
// 导致语料为空、搜索必然 0 命中 —— 那是测试环境问题，不是功能问题。
// 因此 Windows 上把仓库目录换算成同一盘符下的 POSIX 形式（filepath.Abs 会
// 解析到当前盘符），Linux / macOS 上仍用 t.TempDir()。
func grepTestRoot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return t.TempDir()
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Skipf("取不到工作目录: %v", err)
	}
	vol := filepath.VolumeName(cwd)
	posix := "/" + strings.TrimPrefix(filepath.ToSlash(strings.TrimPrefix(cwd, vol)), "/")
	root := path.Join(posix, "tmp-grep-test", strings.NewReplacer("/", "_", "\\", "_").Replace(t.Name()))
	_ = os.RemoveAll(root)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Skipf("无法创建测试语料目录 %s: %v", root, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

// withGrepLogDirs 临时把日志目录指向测试目录。
//
// config.Get() 是进程级单例，测试必须用完恢复，否则会污染同包其它用例
// （它们默认读 /vol1/... 这类真机路径）。
func withGrepLogDirs(t *testing.T, dirs ...string) {
	t.Helper()
	cfg := config.Get()
	old := cfg.LogDirs
	cfg.LogDirs = dirs
	InvalidateDirScanCache()
	t.Cleanup(func() {
		cfg.LogDirs = old
		InvalidateDirScanCache()
	})
}

func writeFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// TestGrepLogsLineNumbers 锁定 1 基行号，且与 /api/log/content 的行序一致。
func TestGrepLogsLineNumbers(t *testing.T) {
	dir := grepTestRoot(t)
	writeFixture(t, dir, "app.log", "line1 ok\nline2 error here\nline3 ok\nline4 error again\nline5 ok\n")
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "error"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 2 {
		t.Fatalf("命中数 = %d, 期望 2（%+v）", len(res.Matches), res.Matches)
	}
	if res.Matches[0].Line != 2 || res.Matches[1].Line != 4 {
		t.Fatalf("行号 = %d,%d, 期望 2,4", res.Matches[0].Line, res.Matches[1].Line)
	}
	if res.TotalMatches != 2 {
		t.Fatalf("TotalMatches = %d, 期望 2", res.TotalMatches)
	}
}

// TestGrepLogsCaseSensitivity 默认忽略大小写；显式要求时区分。
func TestGrepLogsCaseSensitivity(t *testing.T) {
	dir := grepTestRoot(t)
	writeFixture(t, dir, "app.log", "ERROR: boom\n")
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "error"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("默认应忽略大小写，命中 %d 条", len(res.Matches))
	}

	res, err = GrepLogs(context.Background(), &GrepRequest{Query: "error", CaseSensitive: true}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 0 {
		t.Fatalf("区分大小写时应无命中，实际 %d 条", len(res.Matches))
	}
}

// TestGrepLogsRegex 正则模式，以及非法正则的错误分类。
func TestGrepLogsRegex(t *testing.T) {
	dir := grepTestRoot(t)
	writeFixture(t, dir, "app.log", "fail\nfailed\nfatal\n")
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: `fail(ed)?`, Regex: true}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 2 {
		t.Fatalf("正则命中 %d 条，期望 2", len(res.Matches))
	}

	_, err = GrepLogs(context.Background(), &GrepRequest{Query: `fail(`, Regex: true}, "")
	if err == nil {
		t.Fatal("非法正则应报错")
	}
	if !IsGrepInvalidPattern(err) {
		t.Fatalf("错误应可被识别为正则语法错误，实际: %v", err)
	}
	if !errors.Is(err, ErrGrepInvalidPattern) {
		t.Fatalf("错误链里缺少 ErrGrepInvalidPattern")
	}
}

// TestGrepLogsEmptyQuery 空查询直接拒绝，而不是扫一遍全盘再返回空。
func TestGrepLogsEmptyQuery(t *testing.T) {
	dir := grepTestRoot(t)
	withGrepLogDirs(t, dir)
	if _, err := GrepLogs(context.Background(), &GrepRequest{Query: "   "}, ""); err == nil {
		t.Fatal("空查询应报错")
	}
}

// TestGrepLogsSkipsBinaryAndNonLogFiles 二进制不参与匹配；非 .log 不进语料。
func TestGrepLogsSkipsBinaryAndNonLogFiles(t *testing.T) {
	dir := grepTestRoot(t)
	// 带 NUL 的 .log：真实场景是写坏的日志，或误放进 @appdata 的二进制。
	if err := os.WriteFile(filepath.Join(dir, "bad.log"), []byte("needle\x00\x01binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 非日志扩展名不进语料（与文件列表口径一致）。
	writeFixture(t, dir, "notes.txt", "needle\n")
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "needle"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 0 {
		t.Fatalf("不应命中，实际 %+v", res.Matches)
	}
	if res.FilesSkipped != 1 {
		t.Fatalf("应记录 1 个被跳过的文件（二进制），实际 %d", res.FilesSkipped)
	}
}

// TestGrepLogsMaxMatches 全局上限生效，且如实说明被截断。
func TestGrepLogsMaxMatches(t *testing.T) {
	dir := grepTestRoot(t)
	var sb strings.Builder
	for i := 0; i < 100; i++ {
		sb.WriteString("hit line\n")
	}
	writeFixture(t, dir, "app.log", sb.String())
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "hit", MaxMatches: 10}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 10 {
		t.Fatalf("返回 %d 条，期望 10", len(res.Matches))
	}
	if res.TotalMatches != 100 {
		t.Fatalf("TotalMatches = %d, 期望 100（截断前的真实数）", res.TotalMatches)
	}
	if !res.Truncated {
		t.Fatal("触顶后应标记 Truncated")
	}
}

// TestGrepLogsAppFilter 应用过滤只返回该应用的日志。
func TestGrepLogsAppFilter(t *testing.T) {
	dir := grepTestRoot(t)
	writeFixture(t, dir, "qbittorrent/logs/q.log", "needle\n")
	writeFixture(t, dir, "mihomo/m.log", "needle\n")
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "needle", App: "qbittorrent"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("命中 %d 条，期望 1", len(res.Matches))
	}
	if !strings.Contains(res.Matches[0].Path, "qbittorrent") {
		t.Fatalf("命中文件不对: %s", res.Matches[0].Path)
	}
}

// TestGrepLogsSensitiveFilter 命中行同样要过敏感信息脱敏。
func TestGrepLogsSensitiveFilter(t *testing.T) {
	dir := grepTestRoot(t)
	writeFixture(t, dir, "app.log", "connect password=SuperSecret123 done\n")
	withGrepLogDirs(t, dir)

	prev := utils.IsFilterEnabled()
	utils.SetFilterEnabled(true)
	t.Cleanup(func() { utils.SetFilterEnabled(prev) })

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "password"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("命中 %d 条", len(res.Matches))
	}
	if strings.Contains(res.Matches[0].Text, "SuperSecret123") {
		t.Fatalf("敏感信息未脱敏: %s", res.Matches[0].Text)
	}
	if !strings.Contains(res.Matches[0].Text, "[FILTERED]") {
		t.Fatalf("应出现 [FILTERED] 标记: %s", res.Matches[0].Text)
	}
	if res.AppliedFilter != "sensitive" {
		t.Fatalf("AppliedFilter = %q", res.AppliedFilter)
	}
}

// TestGrepLogsLongLineTruncated 超长行按显示上限截断，避免单行撑爆响应体。
func TestGrepLogsLongLineTruncated(t *testing.T) {
	dir := grepTestRoot(t)
	long := "needle" + strings.Repeat("x", grepMaxLineDisplay*2)
	writeFixture(t, dir, "app.log", long+"\n")
	withGrepLogDirs(t, dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "needle"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("命中 %d 条", len(res.Matches))
	}
	if got := len(res.Matches[0].Text); got > grepMaxLineDisplay+32 {
		t.Fatalf("命中行未截断，长度 %d", got)
	}
	if !strings.HasSuffix(res.Matches[0].Text, "[已截断]") {
		t.Fatal("截断标记缺失")
	}
}

// TestGrepLogsRespectsMissingDir 配置里不存在的目录不影响整体搜索。
func TestGrepLogsRespectsMissingDir(t *testing.T) {
	dir := grepTestRoot(t)
	writeFixture(t, dir, "app.log", "needle\n")
	withGrepLogDirs(t, filepath.Join(dir, "does-not-exist"), dir)

	res, err := GrepLogs(context.Background(), &GrepRequest{Query: "needle"}, "")
	if err != nil {
		t.Fatalf("GrepLogs: %v", err)
	}
	if len(res.Matches) != 1 {
		t.Fatalf("命中 %d 条，期望 1", len(res.Matches))
	}
}


// TestReserveGrepBytesEnforcesConcurrentBudget verifies reservations cannot
// oversubscribe the global read budget when workers race.
func TestReserveGrepBytesEnforcesConcurrentBudget(t *testing.T) {
	var used atomic.Int64
	const budget int64 = 100
	if !reserveGrepBytes(&used, 60, budget) {
		t.Fatal("first reservation should fit")
	}
	if reserveGrepBytes(&used, 50, budget) {
		t.Fatal("reservation exceeding remaining budget must fail")
	}
	if got := used.Load(); got != 60 {
		t.Fatalf("failed reservation must not change usage, got %d", got)
	}
	if !reserveGrepBytes(&used, 40, budget) {
		t.Fatal("exactly filling the budget should fit")
	}
	if got := used.Load(); got != budget {
		t.Fatalf("reserved bytes = %d, want %d", got, budget)
	}
}

func TestGrepOneFileRejectsNonRegularFile(t *testing.T) {
	dir := grepTestRoot(t)
	withGrepLogDirs(t, dir)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	agg, interrupted := grepOneFile(context.Background(), grepCandidate{
		path: dir, size: info.Size(), app: "test",
	}, func(string) bool { return false }, 10, "")
	if interrupted {
		t.Fatal("file open failure must not be reported as a timeout")
	}
	if agg.stat.Skipped != "unreadable" {
		t.Fatalf("Skipped = %q, want unreadable", agg.stat.Skipped)
	}
}

func TestGrepOneFileRejectsSymlinkLeaf(t *testing.T) {
	root := grepTestRoot(t)
	outside := t.TempDir()
	outsideFile := writeFixture(t, outside, "secret.log", "secret needle\n")
	link := filepath.Join(root, "linked.log")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	withGrepLogDirs(t, root)
	info, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	agg, _ := grepOneFile(context.Background(), grepCandidate{
		path: link, size: info.Size(), app: "test",
	}, func(line string) bool { return strings.Contains(line, "needle") }, 10, "")
	if agg.stat.Skipped != "unreadable" {
		t.Fatalf("symlink candidate must be rejected, Skipped = %q", agg.stat.Skipped)
	}
	if len(agg.matches) != 0 {
		t.Fatalf("symlink target must not be searched: %+v", agg.matches)
	}
}
