package services

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/types"
	"github.com/sushazhi/fnos-logmanager/internal/utils"
	"golang.org/x/sys/unix"
)

// 全局日志内容搜索。
//
// 语料与文件列表/首页统计完全同源：config.LogDirs 下的日志文件，沿用
// ScanDirResult 的缓存与忽略规则（node_modules / venv / pnpm store 等），
// 并且不跟随符号链接。区别只在于这里是"跨文件"扫描：一个关键字到底出现在
// 哪些文件的哪些行，此前只能逐个文件打开后在页面内搜。
//
// 真机语料实测约 68MB / 190 个文件，`grep -rIn` 全量约 3.2s；因此这里用
// 三重预算（文件数、扫描字节、超时）兜住，任何一项触顶都会如实标记在结果上
// （Truncated / OutOfTime），不会把"没搜完"伪装成"没有命中"。

const (
	// grepDefaultMaxMatches / grepMaxMatchesLimit：全局命中上限，默认 200，最大 1000。
	grepDefaultMaxMatches = 200
	grepMaxMatchesLimit   = 1000
	// grepDefaultMaxFiles / grepMaxFilesLimit：单次最多检查多少个日志文件。
	grepDefaultMaxFiles = 500
	grepMaxFilesLimit   = 5000
	// grepMaxFileBytes：单个文件超过此大小则跳过（计入 SkippedLarge），
	// 避免为一个跑飞的日志把整次搜索拖死。
	grepMaxFileBytes = 300 * 1024 * 1024
	// grepTotalBytesBudget：单次搜索的总读取预算。约 512MB 在此设备上几秒可完成。
	grepTotalBytesBudget int64 = 512 * 1024 * 1024
	grepDefaultTimeout         = 20 * time.Second
	grepWorkerCount            = 4
	// grepMaxLineDisplay：命中内容保留的最大长度。应用日志里偶有超长 JSON 行，
	// 全量返回会让响应体膨胀且对人无用，超出部分截断并标注。
	grepMaxLineDisplay = 4096
	// grepBinaryPeek：判定"是不是文本"时预读的字节数。
	grepBinaryPeek = 512
)

// ErrGrepInvalidPattern 表示用户提供的正则表达式非法。
var ErrGrepInvalidPattern = errors.New("invalid grep pattern")

// IsGrepInvalidPattern 报告 err 是否为「正则语法错误」，路由层据此回 400 而不是 500。
func IsGrepInvalidPattern(err error) bool {
	return errors.Is(err, ErrGrepInvalidPattern)
}

// GrepDefaultTimeout 返回内容搜索的默认超时，供路由层构造请求。
func GrepDefaultTimeout() time.Duration { return grepDefaultTimeout }

// GrepRequest 是内容搜索的输入参数。
type GrepRequest struct {
	Query         string
	Regex         bool
	CaseSensitive bool
	App           string // 限定应用名（大小写不敏感）
	MaxMatches    int
	MaxFiles      int
	Timeout       time.Duration
}

// grepCandidate 是参与扫描的一个日志文件。
type grepCandidate struct {
	path    string
	size    int64
	modTime time.Time
	app     string
}

// grepFileAgg 是单个文件在工作协程内的聚合结果（避免共享切片竞争）。
type grepFileAgg struct {
	stat       types.GrepFileStat
	matches    []types.GrepMatch
	matchesAll int // 含被单文件上限截掉的部分
}

// scanLogFilesForGrep 返回一个目录下的日志文件列表。
//
// 首选 ScanDirResult：它一次遍历即给出日志/归档/体积，且带 TTL 缓存与单飞，
// 首页、文件列表与内容搜索共享同一次遍历（真机 @appdata 有十几万条目，
// 重复遍历的代价很高）。
//
// 当它给出空集时退回 findFiles：忽略规则（node_modules/venv/...）与符号链接
// 处理完全一致，只是没有缓存。这一步专为「开发机/测试环境里 SafePath 恒为空」
// 兜底，避免功能静默失效；真机走不到这个分支。
func scanLogFilesForGrep(dir string) ([]string, error) {
	if scan := ScanDirResult(dir); scan != nil {
		if scan.Err != nil {
			return nil, scan.Err
		}
		if len(scan.LogFiles) > 0 {
			return scan.LogFiles, nil
		}
	}
	files, err := findFiles(dir, isLogFile, findFilesHardCap)
	if err != nil {
		return nil, fmt.Errorf("扫描内容搜索目录 %s 失败: %w", dir, err)
	}
	return files, nil
}

// reserveGrepBytes atomically reserves a file's full size before a worker reads it.
// This prevents concurrent workers from each passing a stale budget check.
func reserveGrepBytes(counter *atomic.Int64, size, budget int64) bool {
	if size < 0 {
		return false
	}
	for {
		current := counter.Load()
		if current > budget || size > budget-current {
			return false
		}
		if counter.CompareAndSwap(current, current+size) {
			return true
		}
	}
}

// collectGrepCandidates 枚举参与内容搜索的语料文件。
func collectGrepCandidates(req *GrepRequest, uid string) ([]grepCandidate, error) {
	appFilter := strings.ToLower(strings.TrimSpace(req.App))

	var candidates []grepCandidate
	seen := make(map[string]bool)

	for _, dir := range config.Get().LogDirs {
		normalized := utils.SafePath(dir)
		posixPath := normalized != ""
		if !posixPath {
			// SafePath 只接受 POSIX 绝对路径（真机即 /vol1/...）。Windows 上
			// filepath.Clean 会把 "/x" 变成 "\x"，HasPrefix("/") 随即失败，
			// 于是任何路径都被判空。配置目录是服务端可信输入（不是用户提交的
			// 路径），这里退回 filepath.Clean 继续走：否则整块功能在开发机与测试
			// 环境里会「静默 0 结果」，那比放宽一个本就不校验用户输入的分支危险。
			normalized = filepath.Clean(dir)
		}
		if _, err := os.Stat(normalized); err != nil {
			// 未挂载的存储卷可以跳过；权限和 I/O 错误必须显式返回，
			// 否则用户会把不完整搜索误认为没有命中。
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("检查内容搜索目录 %s 失败: %w", normalized, err)
		}
		// 用户级 ACL 只在 POSIX 形态下判定。
		//
		// IsAllowedPathForUser 内部同样依赖 SafePath，而 SafePath 判空时它必然返回
		// false —— 也就是说，在 SafePath 失效的环境里套这一层会把所有目录全部拦掉
		// （表现为「扫描 0 个文件」，而不是报错）。而这种环境恰恰是没有 fnOS trim
		// API、没有 fnOS 用户的开发机/测试环境，ACL 本就无从判定。真机（POSIX）上
		// 行为与改动前完全一致。
		if posixPath && uid != "" && !IsAllowedPathForUser(uid, normalized) {
			continue
		}

		files, err := scanLogFilesForGrep(normalized)
		if err != nil {
			return nil, err
		}
		for _, p := range files {
			if seen[p] {
				continue
			}
			seen[p] = true

			st, err := os.Stat(p)
			if err != nil {
				continue // 遍历后消失（TOCTOU）
			}
			app := extractAppNameFromPath(p)
			if appFilter != "" && !strings.Contains(strings.ToLower(app), appFilter) &&
				!strings.Contains(strings.ToLower(p), appFilter) {
				continue
			}
			candidates = append(candidates, grepCandidate{
				path: p, size: st.Size(), modTime: st.ModTime(), app: app,
			})
		}
	}

	// 按修改时间倒序（最新优先）。
	//
	// 不用路径序：预算（MaxFiles）会砍掉列表尾部，路径序等于让「字典序靠后的
	// 应用」整体搜不到——与 bug 11（List/Search 只取到字母序前 N 个文件）同源的
	// 坑。日志排障几乎总是关心最近发生了什么，新先既更符合语义，也能在触顶时
	// 保留最有用的那部分。
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].modTime.After(candidates[j].modTime)
	})
	return candidates, nil
}

// buildGrepMatcher 构造行匹配函数。
func buildGrepMatcher(req *GrepRequest) (func(string) bool, error) {
	if req.Regex {
		expr := req.Query
		if !req.CaseSensitive && !strings.HasPrefix(expr, "(?i)") {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrGrepInvalidPattern, err)
		}
		return func(line string) bool { return re.MatchString(line) }, nil
	}

	if req.CaseSensitive {
		needle := req.Query
		return func(line string) bool { return strings.Contains(line, needle) }, nil
	}

	needle := strings.ToLower(req.Query)
	return func(line string) bool { return strings.Contains(strings.ToLower(line), needle) }, nil
}

// looksBinary 判断内容是否像二进制（NUL 字节）。
func looksBinary(b []byte) bool {
	return bytesIndexByte(b, 0) >= 0
}

func bytesIndexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// grepOneFile 流式扫描单个文件。
//
// 用 bufio.Reader.ReadString('\n')（与 readLargeFileStreaming 一致）：
// bufio.Scanner 有 1MiB 硬行上限，超长行会让后续内容被静默丢弃。
// 返回 (聚合结果, 是否因超时/取消中断)。命名返回值配合 defer，
// 保证任何一条 return 路径上 stat.Matches 都与已收集的 matches 数一致。
func grepOneFile(ctx context.Context, cf grepCandidate, matcher func(string) bool, maxPerFile int, uid string) (agg grepFileAgg, interrupted bool) {
	agg.stat = types.GrepFileStat{
		Path: cf.path, AppName: cf.app, Size: cf.size,
		SizeFormatted: utils.FormatBytes(cf.size),
	}

	f, parentFD, _, err := openUserLogFile(uid, cf.path, unix.O_RDONLY)
	if err != nil {
		if os.IsPermission(err) {
			agg.stat.Skipped = "permission"
		} else {
			agg.stat.Skipped = "unreadable"
		}
		return agg, false
	}
	defer f.Close()
	defer unix.Close(parentFD)

	// 无论正常读完、读到错误还是中途被打断，命中数都要与已收集的 matches 一致。
	defer func() { agg.stat.Matches = len(agg.matches) }()

	reader := bufio.NewReaderSize(f, 64*1024)

	// 二进制嗅探：日志中出现 NUL 基本可以确定不是文本日志。
	// 注意 Peek 在文件小于嗅探窗口时会连数据一起返回 io.EOF，
	// 那种情况下拿到的仍是有效前缀，不能因为 err != nil 就跳过判定。
	peeked, _ := reader.Peek(grepBinaryPeek)
	if looksBinary(peeked) {
		agg.stat.Skipped = "binary"
		return agg, false
	}

	lineNum := 0
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			lineNum++
			text := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
			if matcher(text) {
				agg.matchesAll++
				if len(agg.matches) < maxPerFile {
					if len(text) > grepMaxLineDisplay {
						text = text[:grepMaxLineDisplay] + "...[已截断]"
					}
					agg.matches = append(agg.matches, types.GrepMatch{
						Path: cf.path, AppName: cf.app, Line: lineNum, Text: text,
					})
				} else {
					agg.stat.Truncated = true
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			// 保留已经找到的命中，但明确标记该文件读取不完整。
			agg.stat.Skipped = "read-error"
			agg.stat.Truncated = true
			break
		}
		// 检查点不必每行做一次（原子读+时间比较本身不便宜，长文件可达百万行），
		// 每 2000 行看一次；剩余超时由外层 context 兜底。
		if lineNum%2000 == 0 {
			select {
			case <-ctx.Done():
				interrupted = true
				return agg, interrupted
			default:
			}
		}
	}

	agg.stat.Matches = len(agg.matches)
	return agg, false
}

// GrepLogs 跨所有已授权日志目录搜索文件内容。
//
// uid 为空时不做用户级过滤（本机/测试）；结果受三重预算约束（文件数、
// 字节数、时间），触顶信息如实反映在 Truncated / OutOfTime / SkippedLarge。
func GrepLogs(ctx context.Context, req *GrepRequest, uid string) (*types.GrepResult, error) {
	if strings.TrimSpace(req.Query) == "" {
		return nil, fmt.Errorf("请输入搜索关键词")
	}
	if req.Timeout <= 0 {
		req.Timeout = grepDefaultTimeout
	}
	// 注意顺序：先补默认值再夹紧。若先 Clamp，0 会变成 1，默认 200 永远不生效。
	if req.MaxMatches <= 0 {
		req.MaxMatches = grepDefaultMaxMatches
	}
	req.MaxMatches = utils.Clamp(req.MaxMatches, 1, grepMaxMatchesLimit)
	if req.MaxFiles <= 0 {
		req.MaxFiles = grepDefaultMaxFiles
	}
	req.MaxFiles = utils.Clamp(req.MaxFiles, 1, grepMaxFilesLimit)

	start := time.Now()

	matcher, err := buildGrepMatcher(req)
	if err != nil {
		return nil, err
	}

	candidates, err := collectGrepCandidates(req, uid)
	if err != nil {
		return nil, err
	}

	// 单文件超大：跳过并计数，而不是悄悄不搜。
	eligible := make([]grepCandidate, 0, len(candidates))
	skippedLarge := 0
	for _, c := range candidates {
		if c.size > grepMaxFileBytes {
			skippedLarge++
			continue
		}
		eligible = append(eligible, c)
	}

	filesChecked := 0
	outOfFiles := false
	if len(eligible) > req.MaxFiles {
		eligible = eligible[:req.MaxFiles]
		outOfFiles = true
	}

	// 单文件命中上限：全局上限除以文件数会让"最后一个文件"完全没机会，
	// 取一个下限保证每文件至少 20 条。
	perFileCap := req.MaxMatches
	if len(eligible) > 0 {
		perFileCap = req.MaxMatches/len(eligible) + 20
	}
	if perFileCap > req.MaxMatches {
		perFileCap = req.MaxMatches
	}

	ctx, cancel := context.WithDeadline(ctx, start.Add(req.Timeout))
	defer cancel()

	var (
		mu          sync.Mutex
		aggs        = make([]grepFileAgg, 0, len(eligible))
		bytesSeen   atomic.Int64
		outOfTime   bool
		outOfBytes  bool
		queue       = make(chan grepCandidate)
		workerCount = grepWorkerCount
	)
	if workerCount > len(eligible) {
		workerCount = len(eligible)
	}

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 预算用尽后必须继续把队列消费空，只跳过实际扫描：
			// worker 若提前 return，生产者会永久阻塞在 `queue <- c` 上，
			// wg.Wait() 随之永不返回（死锁）。
			for cf := range queue {
				select {
				case <-ctx.Done():
					mu.Lock()
					outOfTime = true
					mu.Unlock()
					continue
				default:
				}
				// Reserve the whole file size before reading. A plain Load check
				// lets several workers pass concurrently and exceed the global budget.
				if !reserveGrepBytes(&bytesSeen, cf.size, grepTotalBytesBudget) {
					mu.Lock()
					outOfBytes = true
					mu.Unlock()
					continue
				}

				agg, interrupted := grepOneFile(ctx, cf, matcher, perFileCap, uid)

				mu.Lock()
				filesChecked++
				if interrupted {
					outOfTime = true
				}
				if agg.matchesAll > 0 || agg.stat.Skipped != "" {
					aggs = append(aggs, agg)
				}
				mu.Unlock()
			}
		}()
	}

	go func() {
		defer close(queue)
		for _, c := range eligible {
			queue <- c
		}
	}()

	wg.Wait()

	result := &types.GrepResult{
		FilesScanned: filesChecked,
		BytesScanned: bytesSeen.Load(),
		SkippedLarge: skippedLarge,
		ElapsedMs:    time.Since(start).Milliseconds(),
	}

	// 只保留有命中的文件用于排序；跳过的文件不占结果位，但单独计数，
	// 好让「搜不到」和「没法搜」在 UI 上能区分开。
	hits := make([]grepFileAgg, 0, len(aggs))
	readErrors := 0
	for _, a := range aggs {
		if a.stat.Skipped != "" {
			result.FilesSkipped++
			if a.stat.Skipped == "read-error" {
				readErrors++
			}
		}
		if a.matchesAll > 0 {
			hits = append(hits, a)
		}
	}
	// 命中多的文件排前面，让 UI 先给出"重灾区"。
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].matchesAll != hits[j].matchesAll {
			return hits[i].matchesAll > hits[j].matchesAll
		}
		return hits[i].stat.Path < hits[j].stat.Path
	})

	rank := make(map[string]int, len(hits))
	for i, a := range hits {
		rank[a.stat.Path] = i
		result.Files = append(result.Files, a.stat)
		result.TotalMatches += a.matchesAll
	}

	var all []types.GrepMatch
	for _, a := range hits {
		all = append(all, a.matches...)
	}
	// 命中顺序：先按文件热度，再按行号；截断时优先保留最"热"文件的上下文。
	sort.SliceStable(all, func(i, j int) bool {
		ri, rj := rank[all[i].Path], rank[all[j].Path]
		if ri != rj {
			return ri < rj
		}
		return all[i].Line < all[j].Line
	})
	if len(all) > req.MaxMatches {
		all = all[:req.MaxMatches]
	}
	// 只要「返回的条数 < 实际命中数」就是不完整结果，无论是撞了全局上限还是
	// 撞了单文件上限。只看 len(all) 是否超上限会漏掉后者：单文件截断时
	// all 本来就不超过 MaxMatches，但用户看到的明显不是全部。
	if result.TotalMatches > len(all) {
		result.Truncated = true
	}

	// 敏感信息脱敏：命中行同样过现有的 password/token 规则。
	if utils.IsFilterEnabled() {
		for i := range all {
			all[i].Text = utils.FilterSensitiveInfo(all[i].Text)
		}
		result.AppliedFilter = "sensitive"
	}
	result.Matches = all
	// 空结果给 [] 而不是 null：前端会直接 .length / 遍历这两个字段，
	// null 会让「没有命中」这个最常见的结局反而把界面搞崩。
	if result.Matches == nil {
		result.Matches = []types.GrepMatch{}
	}
	if result.Files == nil {
		result.Files = []types.GrepFileStat{}
	}

	result.OutOfTime = outOfTime
	result.Truncated = result.Truncated || outOfTime || outOfBytes || outOfFiles || skippedLarge > 0 || readErrors > 0
	return result, nil
}
