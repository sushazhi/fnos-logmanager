package services

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildFatErrors 造出真机那种「一条规则失败几千个路径」的错误列表。
func buildFatErrors(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf(
			"/vol1/@appdata/incus-probe/containers-snapshots/probe-test/snap1/rootfs/usr/share/doc/pkg-%d/file-%d.gz: remove /vol1/@appdata/incus-probe/containers-snapshots/probe-test/snap1/rootfs/usr/share/doc/pkg-%d/file-%d.gz: directory not empty",
			i, i, i, i))
	}
	return out
}

func TestCollapseRunErrorsKeepsSmallListsIntact(t *testing.T) {
	errs := []string{"a: boom", "b: bang"}
	got := collapseRunErrors(errs)
	if len(got) != 2 || got[0] != "a: boom" {
		t.Fatalf("小列表应原样返回，实际 %v", got)
	}
}

func TestCollapseRunErrorsSummarizesOverflow(t *testing.T) {
	errs := buildFatErrors(5100)
	got := collapseRunErrors(errs)

	if len(got) != historyMaxErrorsPerRun+1 {
		t.Fatalf("应保留 %d 条样本 + 1 条汇总，实际 %d 条", historyMaxErrorsPerRun, len(got))
	}
	summary := got[len(got)-1]
	if !strings.Contains(summary, "另有 5070 条") {
		t.Fatalf("汇总应说明省略了多少条，实际 %q", summary)
	}
	if !strings.Contains(summary, "directory not empty") {
		t.Fatalf("汇总应给出主要成因，实际 %q", summary)
	}
}

func TestCollapseRunErrorsTruncatesLongEntries(t *testing.T) {
	long := strings.Repeat("很长的中文路径", 100) + ": permission denied"
	got := collapseRunErrors([]string{long})
	if len(got) != 1 {
		t.Fatalf("条数不应变化，实际 %d", len(got))
	}
	if !strings.HasSuffix(got[0], "…") {
		t.Fatalf("超长条目应以省略号结尾: %q", got[0])
	}
	if len(got[0]) > historyMaxErrorLength+len("…")+8 {
		t.Fatalf("截断后仍过长: %d 字节", len(got[0]))
	}
	// 不能把多字节字符切坏：结果必须仍是合法 UTF-8。
	if !json.Valid([]byte(strconvQuote(got[0]))) {
		t.Fatalf("截断后不是合法的 UTF-8 字符串: %q", got[0])
	}
}

// strconvQuote 借 JSON 编码校验 UTF-8 合法性（非法字节会被替换成 \\ufffd 之前报错）。
func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestTrimHistoryForSizeDropsOldest 体积超预算时丢弃最旧条目。
func TestTrimHistoryForSizeDropsOldest(t *testing.T) {
	history := make([]CleanRunHistory, 0, 100)
	for i := 0; i < 100; i++ {
		history = append(history, CleanRunHistory{
			RuleID:    fmt.Sprintf("rule-%d", i),
			RuleName:  "清理归档",
			Errors:    collapseRunErrors(buildFatErrors(500)),
			StartedAt: time.Now(), FinishedAt: time.Now(),
		})
	}

	got := trimHistoryForSize(history, historyMaxFileBytes)
	if len(got) >= len(history) {
		t.Fatalf("应丢弃部分旧条目，实际仍为 %d 条", len(got))
	}
	data, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > historyMaxFileBytes {
		t.Fatalf("裁剪后仍超预算: %d > %d", len(data), historyMaxFileBytes)
	}
	// 保留的应是「最新在前」的头部，最旧的那条必须已经不在。
	for _, h := range got {
		if h.RuleID == "rule-99" {
			t.Fatal("最旧条目不应保留")
		}
	}
	if got[0].RuleID != "rule-0" {
		t.Fatalf("最新条目应保留在最前，实际 %q", got[0].RuleID)
	}
}

// TestSanitizeLoadedHistoryShrinksRealWorldFile 复现真机上那个 2.4MB 的文件。
func TestSanitizeLoadedHistoryShrinksRealWorldFile(t *testing.T) {
	history := []CleanRunHistory{
		{RuleID: "r1", RuleName: "清理归档", Errors: buildFatErrors(5100), StartedAt: time.Now(), FinishedAt: time.Now()},
		{RuleID: "r2", RuleName: "清理归档", Errors: buildFatErrors(2550), StartedAt: time.Now(), FinishedAt: time.Now()},
		{RuleID: "r3", RuleName: "删除未安装应用日志", Errors: buildFatErrors(16), StartedAt: time.Now(), FinishedAt: time.Now()},
	}
	before, err := json.MarshalIndent(history, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	// 只锁定「MB 级」这个量级：真机文件是 2.4MB，这里每条的文本略短，
	// 不必逐字节对齐真机体积。
	if len(before) < 1024*1024 {
		t.Fatalf("fixture 应复现真机量级（>1MB），实际 %d 字节", len(before))
	}

	got := sanitizeLoadedHistory(history)
	after, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > historyMaxFileBytes {
		t.Fatalf("净化后仍超预算: %d > %d", len(after), historyMaxFileBytes)
	}
	if len(after) > len(before)/10 {
		t.Fatalf("压缩效果不足: %d → %d", len(before), len(after))
	}
	// 条目本身不能被整体删掉：失败次数（Cleaned/Errors 汇总）是排障依据。
	if len(got) != 3 {
		t.Fatalf("条目数应保持 3，实际 %d", len(got))
	}
}

// TestLoadHistorySelfHealsLegacyFile 升级后旧文件应自动瘦身并保留可解析。
func TestLoadHistorySelfHealsLegacyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "autoclean_history.json")
	legacy := []CleanRunHistory{
		{RuleID: "r1", RuleName: "清理归档", Errors: buildFatErrors(5100)},
	}
	data, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	ac := &AutoCleanState{
		rules:       map[string]*CleanRule{},
		historyFile: path,
		maxHistory:  100,
	}
	if err := ac.loadHistory(); err != nil {
		t.Fatalf("loadHistory: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() >= int64(len(data)) {
		t.Fatalf("旧文件应被压缩回写：%d → %d", len(data), info.Size())
	}
	if info.Size() > historyMaxFileBytes {
		t.Fatalf("回写后仍超预算: %d", info.Size())
	}

	var reread []CleanRunHistory
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &reread); err != nil {
		t.Fatalf("回写后的文件必须仍是合法 JSON: %v", err)
	}
	if len(reread) != 1 {
		t.Fatalf("条目数 = %d, 期望 1", len(reread))
	}
}

// TestSaveHistoryIsBoundedAndAtomic 保存路径同时满足预算与「不落半个文件」。
func TestSaveHistoryIsBoundedAndAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "autoclean_history.json")

	ac := &AutoCleanState{
		rules:       map[string]*CleanRule{},
		historyFile: path,
		maxHistory:  100,
	}
	for i := 0; i < 100; i++ {
		ac.history = append(ac.history, CleanRunHistory{
			RuleID: fmt.Sprintf("r%d", i), RuleName: "清理归档",
			Errors: collapseRunErrors(buildFatErrors(300)),
		})
	}

	if err := ac.saveHistory(); err != nil {
		t.Fatalf("saveHistory: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > historyMaxFileBytes {
		t.Fatalf("落盘体积超预算: %d", info.Size())
	}
	// 临时文件不应残留。
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("不应残留 .tmp 文件（说明 rename 未完成）")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed []CleanRunHistory
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("落盘内容必须是合法 JSON: %v", err)
	}
	if len(parsed) == 0 {
		t.Fatal("不应写出空历史")
	}
}
