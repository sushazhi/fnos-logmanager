package routes

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/services"
	"github.com/sushazhi/fnos-logmanager/internal/types"
	"github.com/sushazhi/fnos-logmanager/internal/utils"
)

// 全局日志内容搜索（跨文件 grep）。
//
// 与 /logs/search 的分工：后者按「文件名 / 大小」找文件，本接口按「内容」找行。
// 语料与文件列表同源（config.LogDirs + ScanDirResult 的忽略规则），所以能在这里
// 搜到的文件，一定也能在文件列表里点开。

// grepMaxQueryLength 是搜索词长度上限。内容搜索常被用于粘一整段报错文本，
// 100 字（文件名搜索的上限）不够用；512 已远超实际需要，同时挡住误粘贴。
const grepMaxQueryLength = 512

// grepConcurrencyLimit 限制同时在飞的全局扫描数。一次扫描会占满 4 个读工作协程，
// 机械盘上并发多份只会互相抢 IO 并把两边都拖垮；宁可让后来的请求快速失败。
const grepConcurrencyLimit = 2

var grepSlots = make(chan struct{}, grepConcurrencyLimit)

// grepSlotsGuard 获取一个扫描名额；满载时返回 false（调用方回 429）。
func grepSlotsGuard() (func(), bool) {
	select {
	case grepSlots <- struct{}{}:
		return func() { <-grepSlots }, true
	default:
		return nil, false
	}
}

type grepQuery struct {
	Query         string `form:"q"`
	Regex         string `form:"regex"`
	CaseSensitive string `form:"caseSensitive"`
	App           string `form:"app"`
	MaxMatches    int    `form:"maxMatches"`
	MaxFiles      int    `form:"maxFiles"`
}

func grepLogsHandler(c *gin.Context) {
	var q grepQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的参数"})
		return
	}

	if q.Query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请输入搜索关键词"})
		return
	}
	if len(q.Query) > grepMaxQueryLength {
		c.JSON(http.StatusBadRequest, gin.H{"error": "搜索词过长"})
		return
	}
	if len(q.App) > maxPatternLength {
		c.JSON(http.StatusBadRequest, gin.H{"error": "应用名过长"})
		return
	}

	release, ok := grepSlotsGuard()
	if !ok {
		// 前端据此提示「稍后再试」，比排队等到超时更容易理解。
		c.Header("Retry-After", "5")
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "已有内容搜索在进行，请稍后重试"})
		return
	}
	defer release()

	req := &services.GrepRequest{
		Query:         q.Query,
		Regex:         stringsEqualFoldTrue(q.Regex),
		CaseSensitive: stringsEqualFoldTrue(q.CaseSensitive),
		App:           q.App,
		MaxMatches:    q.MaxMatches,
		MaxFiles:      q.MaxFiles,
		Timeout:       services.GrepDefaultTimeout(),
	}

	// 用请求上下文：客户端关标签页/取消时立刻停扫，不在后台继续吃磁盘。
	result, err := services.GrepLogs(c.Request.Context(), req, uidFromRequest(c))
	if err != nil {
		if services.IsGrepInvalidPattern(err) {
			// 正则语法错误是用户输入问题，原文回传更有用。
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		slog.Error("grep failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "内容搜索失败"})
		return
	}

	// 非管理员补一层逐文件 ACL。
	//
	// 列表接口只在「目录」粒度过滤，读取单个文件时才做逐文件校验；但本接口会直接
	// 返回日志内容，所以必须对命中文件逐个确认可读，否则越权的内容就从这里漏出去了。
	// 放在服务层之后做，是为了只为「真正命中」的文件付 ACL 往返，不为整个语料付费。
	if !requestIsAdmin(c) {
		filterResultsByReadable(c, result)
	}

	// 展示路径：与 /logs/list 一致，一次批量转换，不逐文件往返 trim。
	applyGrepDisplayPaths(result)

	c.JSON(http.StatusOK, result)
}

// filterResultsByReadable 丢弃当前用户不可读文件的命中。
func filterResultsByReadable(c *gin.Context, result *types.GrepResult) {
	if result == nil {
		return
	}
	checked := make(map[string]bool)
	isReadable := func(p string) bool {
		if v, ok := checked[p]; ok {
			return v
		}
		v := checkFileACL(c, p, "readable")
		checked[p] = v
		return v
	}

	kept := result.Matches[:0]
	for _, m := range result.Matches {
		if isReadable(m.Path) {
			kept = append(kept, m)
		}
	}
	result.Matches = kept

	files := result.Files[:0]
	for _, f := range result.Files {
		if isReadable(f.Path) {
			files = append(files, f)
		}
	}
	result.Files = files

	// TotalMatches 是过滤前、截断前的命中总数；ACL 丢弃后不再有意义，
	// 用实际保留数覆盖，避免前端显示「共 40 处」却只列出 12 处。
	keptTotal := 0
	for _, f := range result.Files {
		keptTotal += f.Matches
	}
	if keptTotal > 0 {
		result.TotalMatches = keptTotal
	}
}

// applyGrepDisplayPaths 为命中文件填充飞牛语义展示路径。
func applyGrepDisplayPaths(result *types.GrepResult) {
	if result == nil || len(result.Files) == 0 {
		return
	}
	paths := make([]string, 0, len(result.Files))
	for _, f := range result.Files {
		paths = append(paths, f.Path)
	}
	display := services.GetTrimClient().ConvertPaths(paths, "")
	if len(display) == 0 {
		return
	}
	byPath := make(map[string]string, len(result.Files))
	for i := range result.Files {
		if d, ok := display[result.Files[i].Path]; ok && d != "" {
			result.Files[i].DisplayPath = d
			byPath[result.Files[i].Path] = d
		} else {
			byPath[result.Files[i].Path] = result.Files[i].Path
		}
	}
	for i := range result.Matches {
		if d, ok := byPath[result.Matches[i].Path]; ok {
			result.Matches[i].DisplayPath = d
		}
	}
}

// requestIsAdmin 报告本次请求是否可按管理员对待。
//
// 判定与 middleware.RequireAdmin 保持一致：网关模式下只信「由本机网关
// （loopback）注入的 x-trim-isadmin」，远端伪造该头不能提权；单机（非网关）模式
// 下每个已登录会话都是管理员，此时不能再叠一层逐文件 ACL —— uid 为空会让所有
// 文件都被判为不可读，把结果整体清空。
func requestIsAdmin(c *gin.Context) bool {
	if !config.IsGatewayMode() {
		return true
	}
	return c.GetHeader("x-trim-isadmin") == "true" && utils.IsLoopbackAddr(c.Request.RemoteAddr)
}

// stringsEqualFoldTrue 把查询串里的布尔开关按「true」解释，其余（含空）为 false。
func stringsEqualFoldTrue(v string) bool {
	return v == "true" || v == "1"
}
