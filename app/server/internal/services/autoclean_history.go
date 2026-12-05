package services

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 自动清理历史的体积控制。
//
// 真机诊断结论（2026-11，/vol1/@appdata/logmanager/config/autoclean_history.json）：
// 条目数上限 maxHistory=100 一直是生效的，但单条记录里的 errors 数组没有上限——
// 一条「清理归档」规则匹配进容器镜像 rootfs（/vol1/@appdata/incus-probe/… 里的
// usr/share/doc/**）后一次性失败 5100 个路径，每条都是完整路径 + 底层错误文本，
// 单条记录 1.46MB；另一条 2550 个，858KB。整个文件因此到 2.4MB，而这文件是每次
// 执行规则都要全量 Marshal + 全量写盘的。
//
// 所以修的是「单条 errors 无上限」，而不是条目数。裁剪原则是保住可行动的信息：
// 同一批失败几乎总是同一个原因（权限/占用/目录非空），因此保留若干条原文样本 +
// 一条说明剩余数量与主要原因的汇总，而不是简单截前 N 条把「失败了多少」丢掉。

const (
	// historyMaxErrorsPerRun 是单条执行记录保留的错误原文数量。
	historyMaxErrorsPerRun = 30
	// historyMaxErrorLength 是单条错误文本的长度上限。失败信息里带完整路径，
	// 深层 rootfs 路径能到三四百字节，对人没有额外价值。
	historyMaxErrorLength = 220
	// historyMaxFileBytes 是历史文件的总体积兜底：超过就丢弃最旧条目。
	// 按裁剪后的单条上界（约 30×220B + 汇总）估算，100 条约 700KB 是极端值，
	// 这里给 256KB，对应正常情况下的几十条完整记录。
	historyMaxFileBytes = 256 * 1024
)

// collapseRunErrors 压缩单次执行的错误列表。
//
// 数量在上限内时原样返回（不改变正常场景的展示）；超出时保留前 N 条作为样本，
// 并追加一条汇总说明「还有多少条、主要是什么原因」。
func collapseRunErrors(errs []string) []string {
	if len(errs) <= historyMaxErrorsPerRun {
		return truncateEachError(errs)
	}

	kept := truncateEachError(errs[:historyMaxErrorsPerRun])
	rest := errs[historyMaxErrorsPerRun:]

	// 主要成因：去掉开头路径后取错误本体分组。失败信息形如
	// "<被删路径>: remove <被删路径>: directory not empty"，冒号后的部分才是原因。
	causes := make(map[string]int, 8)
	for _, e := range rest {
		causes[errorCauseOf(e)]++
	}
	type causeCount struct {
		cause string
		count int
	}
	var ranked []causeCount
	for c, n := range causes {
		ranked = append(ranked, causeCount{cause: c, count: n})
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].count > ranked[j].count })

	top := ""
	if len(ranked) > 0 {
		top = ranked[0].cause
		if ranked[0].count < len(rest) {
			top = fmt.Sprintf("%s（共 %d 类成因）", top, len(ranked))
		}
	}
	kept = append(kept, fmt.Sprintf("…另有 %d 条同类失败已省略，主要成因：%s", len(rest), orBlank(top, "未知")))
	return kept
}

// truncateEachError 限制每条错误的长度，避免单个超长路径把记录撑爆。
func truncateEachError(errs []string) []string {
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		if len(e) > historyMaxErrorLength {
			// 按字节裁会切进多字节字符，退到最后一个完整 rune。
			cut := historyMaxErrorLength
			for cut > 0 && !isRuneStart(e[cut]) {
				cut--
			}
			e = e[:cut] + "…"
		}
		out = append(out, e)
	}
	return out
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// errorCauseOf 提取错误文本里「原因」部分：从右往左找最后一个 ": "，
// 取其后到结尾的片段。找不到时退回整串（长度已在外层受限）。
func errorCauseOf(e string) string {
	if i := strings.LastIndex(e, ": "); i >= 0 {
		cause := strings.TrimSpace(e[i+2:])
		if cause != "" {
			return cause
		}
	}
	return strings.TrimSpace(e)
}

// trimHistoryForSize 从最旧条目开始丢弃，直到序列化体积不超过预算。
//
// 入参顺序约定为「新在前」（与 ac.history 一致），因此从尾部开始丢。
func trimHistoryForSize(history []CleanRunHistory, maxBytes int) []CleanRunHistory {
	if len(history) == 0 {
		return history
	}
	// 先按裁剪后的单条上界粗算，明显不会超预算时跳过序列化开销。
	rough := len(history) * (historyMaxErrorsPerRun*historyMaxErrorLength + 256)
	if rough <= maxBytes {
		return history
	}
	out := history
	for len(out) > 1 {
		data, err := json.MarshalIndent(out, "", "  ")
		if err != nil || len(data) <= maxBytes {
			return out
		}
		out = out[:len(out)-1]
	}
	return out
}

// sanitizeLoadedHistory 让历史上写下的超长条目在下次保存前就被压回预算内。
//
// 这一步决定「升级后那个 2.4MB 的旧文件会不会自己瘦下来」：不加的话，旧条目
// 会原样保留，因为新增的上限只作用于写入路径。
func sanitizeLoadedHistory(history []CleanRunHistory) []CleanRunHistory {
	for i := range history {
		if len(history[i].Errors) == 0 {
			continue
		}
		collapsed := collapseRunErrors(history[i].Errors)
		// 不能用 len 比对：真实超标记录是「条数不变但每条都带超长路径」，
		// 那种情况下长度相同、内容已被截短，必须按内容判断是否需要回写。
		if !equalStrings(collapsed, history[i].Errors) {
			history[i].Errors = collapsed
		}
	}
	// 体积兜底始终执行：函数内部自带「明显不超预算就零开销返回」的粗算。
	return trimHistoryForSize(history, historyMaxFileBytes)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// writeFileAtomic 以「临时文件 + rename」写入。
//
// 自动清理历史每次执行规则都会全量重写，而界面可能在任意时刻读取；
// 直接 os.WriteFile 被读到时会得到半个 JSON（解析失败 = 历史全丢）。
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func orBlank(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
