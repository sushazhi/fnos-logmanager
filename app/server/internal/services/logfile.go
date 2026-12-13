package services

import (
	"bufio"
	"errors"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/notify"
	"github.com/sushazhi/fnos-logmanager/internal/types"
	"github.com/sushazhi/fnos-logmanager/internal/utils"
	"golang.org/x/sys/unix"
)

// Log extensions to consider as log files
var logExtensions = []string{".log"}

// FIX(bug 34): include .tgz so compressed tarballs are recognized by
// isArchiveFile (readArchiveContent already handles them).
var archiveExtensions = []string{".gz", ".bz2", ".xz", ".zip", ".tar", ".tgz", ".tar.gz", ".tar.bz2", ".tar.xz", ".7z", ".rar"}

// Installed apps cache
var (
	cachedInstalledApps   []string
	cachedInstalledAppsMu sync.RWMutex
	installedAppsCacheAt  time.Time
	installedAppsCacheTTL = 60 * time.Second
)

func isArchiveFile(name string) bool {
	lower := strings.ToLower(name)
	for _, ext := range archiveExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// extractAppNameFromPath extracts the application name from a log file path.
func extractAppNameFromPath(logPath string) string {
	parts := strings.Split(logPath, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "@") && i+1 < len(parts) {
			return parts[i+1]
		}
	}

	if strings.HasPrefix(logPath, "/var/log/apps/") {
		rest := strings.TrimPrefix(logPath, "/var/log/apps/")
		appName := strings.Split(rest, "/")[0]
		// FIX(bug 12): rotated-but-not-yet-archived logs (nginx.log.1,
		// nginx.log-20240101, nginx.log.20240101) must strip their rotation
		// suffix too, otherwise the app name stays "nginx.log.1", is never in
		// the installed set, and CleanUninstalledLogs deletes the logs of an
		// INSTALLED app. Match an optional archive extension AND/OR a rotation
		// number/date suffix.
		re := regexp.MustCompile(`\.log(-?\d{8})?((-|\.)\d+)?(\.(gz|bz2|xz|zip|tar(\.gz|\.bz2|\.xz)?|7z|rar))?$`)
		appName = re.ReplaceAllString(appName, "")
		appName = strings.TrimSuffix(appName, ".log")
		if appName != "" {
			return appName
		}
	}

	re := regexp.MustCompile(`/vol\d+/@appdata/([^/]+)`)
	if m := re.FindStringSubmatch(logPath); len(m) > 1 {
		return m[1]
	}

	re = regexp.MustCompile(`/vol\d+/@appshare/([^/]+)`)
	if m := re.FindStringSubmatch(logPath); len(m) > 1 {
		return m[1]
	}

	return ""
}

// ignoredLogDirs are directory names that never contain logs (package caches,
// language virtual environments, build artifacts). Recursing into them wastes
// time and surfaces non-log files (e.g. service-2.json.gz in a venv) as
// "archive logs". Matched by directory name at any depth.
//
// PERF(@appdata, 2026-09): real-machine measurement on fnOS OECT showed
// /vol1/@appdata holds 77,741 entries but only 60 .log files. A single app
// (deepseek.harness) contributed 76,160 of them via bundled package caches
// (node_modules, pnpm store, npm _cacache), making a full walk take 0.76s
// instead of 0.034s (22.7x). The pre-existing names below did not match the
// ACTUAL directory names found on disk, so nothing was skipped. Both the
// canonical and the observed variants are listed here.
var ignoredLogDirs = map[string]bool{
	// --- language virtual environments / interpreters ---
	"venv":          true,
	".venv":         true,
	"virtualenv":    true,
	"site-packages": true,
	"__pycache__":   true,
	".pytest_cache": true,
	".mypy_cache":   true,
	".ruff_cache":   true,
	".tox":          true,
	".conda":        true,

	// --- node / JS package managers ---
	"node_modules":     true,
	".pnpm-store":      true,
	"pnpm-store":       true,
	".npm":             true,
	"_cacache":         true,
	".yarn":            true,
	".yarn-cache":      true,
	"bower_components": true,
	".next":            true,
	".nuxt":            true,
	".svelte-kit":      true,
	".turbo":           true,
	".parcel-cache":    true,
	".vite":            true,

	// --- build / VCS artifacts ---
	// NOTE: "build" and "target" are deliberately NOT listed as ignored — Go
	// and Rust projects routinely write logs into them, and skipping them
	// would hide real log files from the list/search/clean paths.
	".git":          true,
	".svn":          true,
	".hg":           true,
	"dist":          true,
	".cache":        true,
	".gradle":       true,
	".m2":           true,
	"__snapshots__": true,

	// --- deepseek.harness / DSH runtime caches observed under @appdata ---
	// PERF: these names are what actually appear on this NAS; without them the
	// harness profile walk alone costs ~76k directory entries.
	//
	// IMPORTANT: only cache-shaped directories are listed. "dsh-data" and
	// "profiles" are deliberately NOT ignored wholesale — they are containers
	// holding genuinely useful logs deep inside (e.g.
	// dsh-data/profiles/web/.plugin-manager/logs/*/pnpm.log). The real bulk
	// sits in the node_modules directory nested below them, which the
	// "node_modules" entry above already prunes.
	"pnpm-home":   true,
	"pnpm-env":    true,
	"npm-cache":   true,
	"dsh-runtime": true,
}

// isIgnoredLogDir reports whether a directory name should be skipped during
// log scanning.
func isIgnoredLogDir(name string) bool {
	return ignoredLogDirs[name]
}

// findFiles recursively walks a directory and returns files matching the filter function.
// Known non-log directories (venv, node_modules, site-packages, ...) are skipped
// so package data files are never surfaced as logs or archive logs.
//
// FIX(bug 11): the previous implementation returned filepath.SkipDir as soon as
// len(results) reached `limit`, which — because the walk is depth-first in
// lexicographic order — only ever returned the FIRST `limit` files alphabetically
// and never descended into later subdirs. Callers then sorted by ModTime and
// truncated, so the NEWEST logs (often in lexicographically-later paths) could
// be permanently missing from List/Search/Stats/Clean. Walk the entire tree now
// (bounded only by a generous hard cap to prevent OOM on pathological trees);
// callers that care about recency sort by ModTime before truncating, so the
// newest files are always included.
const findFilesHardCap = 100000

func findFiles(dir string, filterFn func(string) bool, limit int) ([]string, error) {
	var results []string

	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			// Any unreadable subtree makes the inventory incomplete. In
			// particular, destructive callers must never act on partial results.
			return walkErr
		}
		// WalkDir does not follow symlinks; skip them explicitly as well.
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() && isIgnoredLogDir(entry.Name()) {
			return filepath.SkipDir
		}
		if !entry.IsDir() && filterFn(entry.Name()) {
			results = append(results, path)
			if len(results) >= findFilesHardCap {
				return fmt.Errorf("日志扫描超过安全上限 %d", findFilesHardCap)
			}
		}
		return nil
	})

	if err != nil {
		return results, err
	}
	return results, nil
}

// getInstalledApps returns the list of installed apps, with caching.
func getInstalledApps() ([]string, error) {
	cachedInstalledAppsMu.RLock()
	if cachedInstalledApps != nil && time.Since(installedAppsCacheAt) < installedAppsCacheTTL {
		defer cachedInstalledAppsMu.RUnlock()
		return cachedInstalledApps, nil
	}
	cachedInstalledAppsMu.RUnlock()

	cachedInstalledAppsMu.Lock()
	defer cachedInstalledAppsMu.Unlock()

	// Double-check after acquiring write lock
	if cachedInstalledApps != nil && time.Since(installedAppsCacheAt) < installedAppsCacheTTL {
		return cachedInstalledApps, nil
	}

	apps, err := execAppcenterList()
	if err != nil {
		// FIX(bug 3): never cache an empty list on failure. Caching []string{}
		// here made CleanUninstalledLogs treat every log-bearing app as
		// "uninstalled" and delete all their logs, and made ListLogFiles report
		// CanDelete=true for everything. Return the error and keep the stale
		// cache (if any) so callers abort safely instead of acting on wrong data.
		slog.Warn("failed to get installed apps from appcenter-cli", "error", err)
		return nil, err
	}

	cachedInstalledApps = apps
	installedAppsCacheAt = time.Now()
	return apps, nil
}

func execAppcenterList() ([]string, error) {
	output, err := execCommand("appcenter-cli", []string{"list"}, 10000)
	if err != nil {
		return nil, err
	}

	var apps []string
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for _, line := range lines {
		if strings.Contains(line, "│") && !strings.Contains(line, "APP NAME") && !strings.Contains(line, "────") {
			parts := strings.Split(line, "│")
			if len(parts) >= 2 {
				appName := strings.TrimSpace(parts[1])
				if appName != "" {
					apps = append(apps, appName)
				}
			}
		}
	}
	return apps, nil
}

func execCommand(cmd string, args []string, timeoutMs int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()

	var stdout, stderr bytes.Buffer
	c := exec.CommandContext(ctx, cmd, args...)
	c.Stdout = &stdout
	c.Stderr = &stderr

	if err := c.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("命令执行超时: %s %v", cmd, args)
		}
		return "", fmt.Errorf("命令执行失败: %s: %s", err, strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}

// GetAppNames returns all unique application names from log files.
func GetAppNames() ([]string, error) {
	appNameSet := make(map[string]bool)

	for _, dir := range config.Get().LogDirs {
		normalizedDir := utils.SafePath(dir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
			continue
		}

		files, err := findFiles(normalizedDir, isLogFile, findFilesHardCap)
		if err != nil {
			return nil, fmt.Errorf("扫描应用名称目录 %s 失败: %w", normalizedDir, err)
		}

		for _, file := range files {
			info, err := os.Stat(file)
			if err != nil || info.Size() == 0 {
				continue
			}

			if appName := extractAppNameFromPath(file); appName != "" {
				appNameSet[appName] = true
			}
		}
	}

	var result []string
	for name := range appNameSet {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

// UserAuthorizedDirs returns the folders the user authorized via the fnOS
// file picker (trim.file.getUserAccessibleFolders). Returns nil when the user
// is unknown or the trim service is unavailable.
func UserAuthorizedDirs(uid string) []string {
	if uid == "" {
		return nil
	}
	folders, err := GetTrimClient().GetUserAccessibleFolders(uid)
	if err != nil {
		return nil
	}
	return folders
}

// IsAllowedPathForUser extends the config LogDirs whitelist with the user's
// trim-authorized folders. Services-level gates must use this instead of bare
// IsAllowedPath against LogDirs, otherwise picker-added custom dirs that pass
// the route-level ACL get silently filtered here.
func IsAllowedPathForUser(uid, path string) bool {
	if utils.IsAllowedPath(path, config.Get().LogDirs) {
		return true
	}
	return utils.IsAllowedPath(path, UserAuthorizedDirs(uid))
}

// ListLogFiles lists log files in the specified directories.
//
// PERF(@appdata, 2026-09): previously this walked each directory TWICE (once
// for logs via findFiles, once for archives) and then os.Stat'ed every hit.
// On a real NAS /vol1/@appdata holds 77,741 entries for just 60 logs, so that
// double walk dominated the request. It now reuses ScanDirResult, which walks
// once, records sizes/mod-times from DirEntry.Info() (no per-file stat), and
// is TTL-cached + single-flighted, so browsing a directory and the homepage
// stats share the same traversal.
func ListLogFiles(dir string, limit int, uid string) ([]types.LogFile, error) {
	searchDirs := config.Get().LogDirs
	if dir != "" {
		searchDirs = []string{dir}
	}

	var results []types.LogFile
	// FIX(bug 3): if we cannot determine the installed-app set (appcenter-cli
	// error), treat every app-named log as NOT deletable (canDelete=false) rather
	// than deleting all of them. Empty installedSet would otherwise make every
	// app-named file look uninstalled and surface a delete button everywhere.
	installedApps, installedErr := getInstalledApps()
	installedSet := make(map[string]bool)
	for _, app := range installedApps {
		installedSet[app] = true
	}

	for _, searchDir := range searchDirs {
		normalizedDir := utils.SafePath(searchDir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
			continue
		}
		if dir != "" && !IsAllowedPathForUser(uid, dir) {
			continue
		}

		scan := ScanDirResult(normalizedDir)
		if scan == nil {
			continue
		}
		if scan.Err != nil {
			return nil, scan.Err
		}

		// 一次遍历同时拿到日志与归档（归档仅在浏览具体目录时展示）。
		files := scan.LogFiles
		if dir != "" {
			files = make([]string, 0, len(scan.LogFiles)+len(scan.ArchiveFiles))
			files = append(files, scan.LogFiles...)
			files = append(files, scan.ArchiveFiles...)
		}

		for _, file := range files {
			meta, ok := scan.metaFor(file)
			if !ok {
				// 文件在遍历后消失（TOCTOU），跳过而不是报错。
				continue
			}

			appName := extractAppNameFromPath(file)
			canDelete := false
			if appName != "" && installedErr == nil {
				canDelete = !installedSet[appName]
			}

			results = append(results, types.LogFile{
				Path:          file,
				Size:          meta.Size,
				SizeFormatted: utils.FormatBytes(meta.Size),
				Modified:      meta.ModTime,
				AppName:       &appName,
				CanDelete:     canDelete,
				IsArchive:     isArchiveFile(file),
			})
		}
	}

	// Sort by modified time descending (newest first)
	sort.Slice(results, func(i, j int) bool {
		return results[i].Modified.After(results[j].Modified)
	})

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// ListArchiveFiles lists archive files in log directories.
func ListArchiveFiles(limit int) ([]types.ArchiveFile, error) {
	var results []types.ArchiveFile

	for _, dir := range config.Get().LogDirs {
		normalizedDir := utils.SafePath(dir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
			continue
		}

		files, err := findFiles(normalizedDir, isArchiveFile, limit)
		if err != nil {
			return nil, fmt.Errorf("扫描归档目录 %s 失败: %w", normalizedDir, err)
		}

		for _, file := range files {
			info, err := os.Stat(file)
			if err != nil {
				continue
			}

			results = append(results, types.ArchiveFile{
				Path:          file,
				Size:          info.Size(),
				SizeFormatted: utils.FormatBytes(info.Size()),
				Modified:      info.ModTime(),
				Type:          filepath.Ext(file),
			})
		}
	}

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// ListLargeLogFiles lists log files above a size threshold.
func ListLargeLogFiles(thresholdBytes int64, limit int) ([]types.LogFile, error) {
	var results []types.LogFile
	var scanErrors []error
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, dir := range config.Get().LogDirs {
		wg.Add(1)
		go func(d string) {
			defer wg.Done()

			normalizedDir := utils.SafePath(d)
			if normalizedDir == "" {
				return
			}
			if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
				return
			}

			files, err := findFiles(normalizedDir, isLogFile, findFilesHardCap)
			if err != nil {
				mu.Lock()
				scanErrors = append(scanErrors, fmt.Errorf("扫描大文件目录 %s 失败: %w", normalizedDir, err))
				mu.Unlock()
				return
			}

			for _, file := range files {
				info, err := os.Stat(file)
				if err != nil {
					continue
				}
				if info.Size() >= thresholdBytes {
					mu.Lock()
					results = append(results, types.LogFile{
						Path:          file,
						Size:          info.Size(),
						SizeFormatted: utils.FormatBytes(info.Size()),
						Modified:      info.ModTime(),
					})
					mu.Unlock()
				}
			}
		}(dir)
	}
	wg.Wait()
	if len(scanErrors) > 0 {
		return nil, errors.Join(scanErrors...)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Size > results[j].Size
	})

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// SearchLogFilesByName searches for log files by name pattern.
func SearchLogFilesByName(pattern string, limit int) ([]types.LogFile, error) {
	safePattern := utils.EscapeRegExp(pattern)
	re, err := regexp.Compile("(?i)" + safePattern)
	if err != nil {
		return nil, err
	}

	var results []types.LogFile
	var scanErrors []error
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, dir := range config.Get().LogDirs {
		wg.Add(1)
		go func(d string) {
			defer wg.Done()

			normalizedDir := utils.SafePath(d)
			if normalizedDir == "" {
				return
			}
			if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
				return
			}

			files, err := findFiles(normalizedDir, func(name string) bool {
				return isLogFile(name) && re.MatchString(name)
			}, findFilesHardCap)
			if err != nil {
				mu.Lock()
				scanErrors = append(scanErrors, fmt.Errorf("搜索日志目录 %s 失败: %w", normalizedDir, err))
				mu.Unlock()
				return
			}

			for _, file := range files {
				info, err := os.Stat(file)
				if err != nil {
					continue
				}
				appName := extractAppNameFromPath(file)

				mu.Lock()
				results = append(results, types.LogFile{
					Path:          file,
					Size:          info.Size(),
					SizeFormatted: utils.FormatBytes(info.Size()),
					Modified:      info.ModTime(),
					AppName:       &appName,
				})
				mu.Unlock()
			}
		}(dir)
	}
	wg.Wait()
	if len(scanErrors) > 0 {
		return nil, errors.Join(scanErrors...)
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Modified.After(results[j].Modified)
	})

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// GetLogStats returns aggregate statistics about all log files.
func GetLogStats() (types.LogStats, error) {
	var stats types.LogStats

	// 每个目录只遍历一次（并按 TTL 缓存），与 /api/dirs 共享同一次扫描，
	// 避免首页两个接口并发触发时对同一棵树重复扫描。
	for _, scan := range scanDirsParallel(config.Get().LogDirs) {
		if scan.Err != nil {
			return types.LogStats{}, scan.Err
		}
		stats.TotalLogs += len(scan.LogFiles)
		stats.TotalSize += scan.LogSize
		stats.LargeFiles += scan.LargeLogFiles
		stats.TotalArchives += len(scan.ArchiveFiles)
	}

	stats.TotalSizeFormatted = utils.FormatBytes(stats.TotalSize)
	return stats, nil
}

// ReadLogFileAt reads content from a log file WITHOUT restricting to LogDirs.
// Caller MUST have already validated the path (e.g. verified it is a regular file
// opened by a process via /proc/<pid>/fd). Performs symlink and regular-file checks.
func ReadLogFileAt(filePath string, options types.ReadLogOptions) (types.ReadLogResult, error) {
	normalizedPath := utils.SafePath(filePath)
	if normalizedPath == "" {
		return types.ReadLogResult{}, fmt.Errorf("不允许访问此文件")
	}
	// 拒绝符号链接，防止指向任意文件
	if utils.IsSymlinkPath(normalizedPath) {
		return types.ReadLogResult{}, fmt.Errorf("不允许通过符号链接读取")
	}

	info, err := os.Stat(normalizedPath)
	if err != nil {
		return types.ReadLogResult{}, err
	}
	if !info.Mode().IsRegular() {
		return types.ReadLogResult{}, fmt.Errorf("不是有效的常规文件")
	}

	maxLines := options.MaxLines
	if maxLines <= 0 {
		maxLines = config.Get().LogFile.MaxPreviewLines
	}
	maxPreviewBytes := config.Get().LogFile.MaxPreviewBytes

	// Small file: read entirely into memory
	if info.Size() <= maxPreviewBytes {
		data, err := os.ReadFile(normalizedPath)
		if err != nil {
			return types.ReadLogResult{}, err
		}

		content := string(data)
		allLines := strings.Split(content, "\n")
		// FIX(bug 21): report a line count consistent with the streaming path.
		// strings.Split includes a phantom trailing empty element when the file
		// ends with "\n" (e.g. "a\nb\n" -> ["a","b",""]), and an empty file counts
		// as 1. Normalize so empty file = 0 and a trailing newline is not a line.
		totalLines := countLinesInContent(content)

		var selectedLines []string
		var truncated bool

		if options.Tail {
			start := 0
			if totalLines > maxLines {
				start = totalLines - maxLines
				truncated = true
			}
			selectedLines = allLines[start:]
		} else {
			end := options.Offset + maxLines
			if end > totalLines {
				end = totalLines
			}
			if options.Offset < totalLines {
				selectedLines = allLines[options.Offset:end]
			}
			if end < totalLines {
				truncated = true
			}
		}

		return types.ReadLogResult{
			Content:       utils.FilterSensitiveInfo(strings.Join(selectedLines, "\n")),
			TotalLines:    totalLines,
			Size:          info.Size(),
			SizeFormatted: utils.FormatBytes(info.Size()),
			Truncated:     truncated,
			HasMore:       truncated,
		}, nil
	}

	// Large file: stream read. This helper is used only by the internal
	// already-authorized /proc-fd reader; open once and stream from that handle.
	f, err := os.Open(normalizedPath)
	if err != nil { return types.ReadLogResult{}, err }
	defer f.Close()
	return readLargeFileStreaming(f, options, info.Size())
}

// countLinesInContent returns the number of lines in a string, where an empty
// string is 0 lines and a trailing newline does not create an extra line.
// Used to keep the small-file and streaming line counts identical.
func countLinesInContent(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// openUserLogParent pins an authorized parent directory and returns its leaf.
func openUserLogParent(uid, filePath string) (int, string, error) {
	normalized := utils.SafePath(filePath)
	if normalized == "" || !IsAllowedPathForUser(uid, filePath) { return -1, "", fmt.Errorf("不允许访问此文件") }
	roots := append([]string{}, config.Get().LogDirs...)
	roots = append(roots, UserAuthorizedDirs(uid)...)
	for _, root := range roots {
		root = utils.SafePath(root)
		if root == "" { continue }
		rel, err := filepath.Rel(root, normalized)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) { continue }
		fd, err := openRestoreDir(filepath.Dir(normalized), false)
		if err != nil { return -1, "", err }
		return fd, filepath.Base(normalized), nil
	}
	return -1, "", fmt.Errorf("不允许访问此文件")
}

func openUserLogFile(uid, filePath string, flags int) (*os.File, int, string, error) {
	parentFD, leaf, err := openUserLogParent(uid, filePath)
	if err != nil { return nil, -1, "", err }
	fd, err := unix.Openat(parentFD, leaf, flags|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil { _ = unix.Close(parentFD); return nil, -1, "", err }
	f := os.NewFile(uintptr(fd), filePath)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close(); _ = unix.Close(parentFD)
		if err != nil { return nil, -1, "", err }
		return nil, -1, "", fmt.Errorf("不是有效的常规文件")
	}
	return f, parentFD, leaf, nil
}

// ReadLogFile reads content through a no-follow descriptor pinned to an
// authorized directory, avoiding a path re-open after validation.
func ReadLogFile(filePath string, options types.ReadLogOptions, uid string) (types.ReadLogResult, error) {
	f, parentFD, _, err := openUserLogFile(uid, filePath, unix.O_RDONLY)
	if err != nil { return types.ReadLogResult{}, err }
	defer f.Close()
	defer unix.Close(parentFD)
	info, err := f.Stat()
	if err != nil { return types.ReadLogResult{}, err }
	maxLines := options.MaxLines
	if maxLines <= 0 { maxLines = config.Get().LogFile.MaxPreviewLines }
	maxPreviewBytes := config.Get().LogFile.MaxPreviewBytes
	if info.Size() <= maxPreviewBytes {
		data, err := io.ReadAll(io.LimitReader(f, maxPreviewBytes+1))
		if err != nil { return types.ReadLogResult{}, err }
		content := string(data)
		allLines := strings.Split(content, "\n")
		totalLines := countLinesInContent(content)
		var selectedLines []string
		var truncated bool
		if options.Tail {
			start := 0
			if totalLines > maxLines { start = totalLines-maxLines; truncated = true }
			selectedLines = allLines[start:]
		} else {
			end := options.Offset+maxLines
			if end > totalLines { end = totalLines }
			if options.Offset < totalLines { selectedLines = allLines[options.Offset:end] }
			if end < totalLines { truncated = true }
		}
		return types.ReadLogResult{Content: utils.FilterSensitiveInfo(strings.Join(selectedLines, "\n")), TotalLines: totalLines, Size: info.Size(), SizeFormatted: utils.FormatBytes(info.Size()), Truncated: truncated, HasMore: truncated}, nil
	}
	return readLargeFileStreaming(f, options, info.Size())
}

func readLargeFileStreaming(f *os.File, options types.ReadLogOptions, fileSize int64) (types.ReadLogResult, error) {
	maxLines := options.MaxLines
	if maxLines <= 0 {
		maxLines = config.Get().LogFile.MaxPreviewLines
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return types.ReadLogResult{}, err
	}

	// FIX(bug 20): bufio.Scanner hard-caps a single line at its max buffer
	// (1 MiB); an over-long line makes Scan() return false (ErrTooLong) and the
	// loop stops, silently dropping every line AFTER it — which, for tail, is
	// exactly the newest data. Switch to bufio.Reader.ReadString('\n') which
	// streams arbitrarily long lines without a cap.
	reader := bufio.NewReader(f)

	totalLines := 0
	var lineBuffer []string
	maxBuf := maxLines

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			totalLines++
			// Strip the trailing '\n' (and optional '\r' for CRLF logs) to match
			// the small-file strings.Split behavior.
			trimmed := strings.TrimRight(line, "\n")
			trimmed = strings.TrimSuffix(trimmed, "\r")
			if options.Tail {
				lineBuffer = append(lineBuffer, trimmed)
				if len(lineBuffer) > maxBuf {
					lineBuffer = lineBuffer[1:]
				}
			} else {
				if totalLines > options.Offset && len(lineBuffer) < maxBuf {
					lineBuffer = append(lineBuffer, trimmed)
				}
			}
		}
		if err != nil {
			break
		}
	}

	content := strings.Join(lineBuffer, "\n")
	truncated := false
	if options.Tail {
		truncated = len(lineBuffer) < totalLines
	} else {
		truncated = (options.Offset + maxLines) < totalLines
	}

	return types.ReadLogResult{
		Content:       utils.FilterSensitiveInfo(content),
		TotalLines:    totalLines,
		Size:          fileSize,
		SizeFormatted: utils.FormatBytes(fileSize),
		Truncated:     truncated,
		HasMore:       truncated,
	}, nil
}

// TruncateLogFile empties a regular log file without following symlinks.
func TruncateLogFile(filePath string, uid string) error {
	f, parentFD, _, err := openUserLogFile(uid, filePath, unix.O_WRONLY)
	if err != nil { return err }
	defer unix.Close(parentFD)
	defer f.Close()
	return unix.Ftruncate(int(f.Fd()), 0)
}

// DeleteLogFile removes a regular log file relative to a pinned parent directory.
func DeleteLogFile(filePath string, uid string) error {
	f, parentFD, leaf, err := openUserLogFile(uid, filePath, unix.O_RDONLY)
	if err != nil { return err }
	_ = f.Close()
	defer unix.Close(parentFD)
	return unix.Unlinkat(parentFD, leaf, 0)
}

// GetDirInfo computes DirInfo (exists, log/archive counts, total size) for a single path.
func GetDirInfo(dir string) types.DirInfo {
	return dirInfoFromScan(dir, ScanDirResult(dir))
}

// dirInfoFromScan 把目录扫描结果转换为对外的目录信息。
func dirInfoFromScan(dir string, scan *dirScanResult) types.DirInfo {
	return types.DirInfo{
		Path:         dir,
		Exists:       scan.Exists,
		LogCount:     len(scan.LogFiles),
		ArchiveCount: len(scan.ArchiveFiles),
		TotalSize:    utils.FormatBytes(scan.LogSize + scan.ArchiveSize),
	}
}

// GetDirsInfo returns information about all log directories.
//
// 各目录并行扫描（受 dirScanConcurrency 限制），并复用 ScanDirResult 的缓存，
// 因此首页同时请求 /api/dirs 与 /api/logs/stats 时不会重复遍历目录树。
func GetDirsInfo() ([]types.DirInfo, error) {
	dirs := config.Get().LogDirs
	scans := scanDirsParallel(dirs)

	results := make([]types.DirInfo, 0, len(dirs))
	for i, dir := range dirs {
		if scans[i].Err != nil {
			return nil, scans[i].Err
		}
		results = append(results, dirInfoFromScan(dir, scans[i]))
	}

	return results, nil
}

// GetUserDirsInfo returns DirInfo entries for the given user's fnOS-authorized
// folders (trim.file.getUserAccessibleFolders). Used to keep custom dirs visible
// after page refresh / service restart. Returns nil when the trim API is unavailable.
func GetUserDirsInfo(uid string) []types.DirInfo {
	if uid == "" {
		return nil
	}
	folders, err := GetTrimClient().GetUserAccessibleFolders(uid)
	if err != nil || len(folders) == 0 {
		return nil
	}
	result := make([]types.DirInfo, 0, len(folders))
	for _, f := range folders {
		result = append(result, GetDirInfo(f))
	}
	return result
}

// DelUserDir removes the user's authorization for the given folder
// (trim.file.delUserAccessibleFolder). Returns error if the trim API fails.
func DelUserDir(uid, path string) error {
	if uid == "" || path == "" {
		return fmt.Errorf("缺少用户或路径")
	}
	_, err := GetTrimClient().DelUserAccessibleFolder(uid, path)
	return err
}

// uninstalledNotifyCooldown throttles the non-empty-leftover reminder so a
// scheduled rule does not spam the notification channels on every run.
const uninstalledNotifyCooldown = 24 * time.Hour

var (
	uninstalledNotifyMu   sync.Mutex
	lastUninstalledNotify time.Time
)

// CleanUninstalledLogs cleans log files belonging to uninstalled applications.
// Files are moved into the recycle bin (restorable) instead of being deleted;
// empty leftover directories of uninstalled apps are removed directly, and
// non-empty ones are reported via notification — never auto-deleted, mirroring
// the manual leftover-clean safety model.
func CleanUninstalledLogs() (types.CleanLogResult, error) {
	result := types.CleanLogResult{}
	installedApps, err := getInstalledApps()
	if err != nil {
		return result, err
	}
	installedSet := make(map[string]bool)
	for _, app := range installedApps {
		installedSet[strings.ToLower(app)] = true
	}

	var filesToTrash []string
	for _, dir := range config.Get().LogDirs {
		normalizedDir := utils.SafePath(dir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
			continue
		}

		files, err := findFiles(normalizedDir, isLogFile, findFilesHardCap)
		if err != nil {
			return result, fmt.Errorf("扫描待清理目录 %s 失败，未执行清理: %w", normalizedDir, err)
		}
		filesToTrash = append(filesToTrash, files...)
	}

	for _, file := range filesToTrash {
		appName := extractAppNameFromPath(file)
		if appName == "" || installedSet[strings.ToLower(appName)] || reservedAppDirs[appName] {
			continue
		}
		// Recycle bin instead of hard delete, so every moved file stays
		// restorable via the same manifest mechanism as the manual
		// leftover clean.
		trashDir := recycleDirForPath(file, defaultRecycleUID)
		if err := moveToTrash(file, trashDir, file); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", file, err.Error()))
		} else {
			result.Cleaned++
		}
	}

	removed, nonEmpty, dirErr := removeEmptyUninstalledDirs(config.Get().LogDirs, installedSet)
	result.Cleaned += removed
	if dirErr != nil {
		return result, dirErr
	}

	if len(nonEmpty) > 0 {
		apps := make([]string, 0, len(nonEmpty))
		for app := range nonEmpty {
			apps = append(apps, app)
		}
		sort.Strings(apps)
		for _, app := range apps {
			result.Reminded = append(result.Reminded, fmt.Sprintf("%s: %s", app, nonEmpty[app]))
		}
		notifyUninstalledLeftovers(nonEmpty)
	}

	return result, nil
}

// removeEmptyUninstalledDirs walks the given dirs and removes empty
// directories whose app is uninstalled (per installedSet). Walk roots are
// never removed. Dirs are processed deepest-first so emptiness cascades
// upward after children are removed. Returns the number of removed dirs and,
// per uninstalled app, the shallowest directory that is still non-empty after
// cleaning (candidates for manual review, never removed here).
func removeEmptyUninstalledDirs(dirs []string, installedSet map[string]bool) (int, map[string]string, error) {
	nonEmpty := map[string]string{}
	var candidates []string

	// Finish every traversal before deleting anything. A failed or partial
	// walk must not be interpreted as proof that the remaining directories
	// are safe to clean.
	for _, dir := range dirs {
		normalizedDir := utils.SafePath(dir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, nil, fmt.Errorf("检查卸载应用目录 %s 失败，未执行目录清理: %w", normalizedDir, err)
		}

		walkErr := filepath.WalkDir(normalizedDir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				return nil
			}
			if isIgnoredLogDir(entry.Name()) {
				return filepath.SkipDir
			}
			if path == normalizedDir {
				return nil
			}
			appName := extractAppNameFromPath(path)
			if appName == "" || installedSet[strings.ToLower(appName)] || reservedAppDirs[appName] {
				return nil
			}
			candidates = append(candidates, path)
			return nil
		})
		if walkErr != nil {
			return 0, nil, fmt.Errorf("扫描卸载应用目录 %s 失败，未执行目录清理: %w", normalizedDir, walkErr)
		}
	}

	// Preflight directory readability before the first destructive operation.
	for _, dir := range candidates {
		if _, err := os.ReadDir(dir); err != nil && !os.IsNotExist(err) {
			return 0, nil, fmt.Errorf("检查卸载应用目录 %s 失败，未执行目录清理: %w", dir, err)
		}
	}

	// Reverse lexicographic order visits every child before its parent.
	sort.Sort(sort.Reverse(sort.StringSlice(candidates)))
	removed := 0
	for _, dir := range candidates {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, nonEmpty, fmt.Errorf("读取卸载应用目录 %s 失败，目录清理可能不完整: %w", dir, err)
		}
		if len(entries) > 0 {
			appName := extractAppNameFromPath(dir)
			if prev, ok := nonEmpty[appName]; !ok || len(dir) < len(prev) {
				nonEmpty[appName] = dir
			}
			continue
		}
		if err := os.Remove(dir); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, nonEmpty, fmt.Errorf("删除空目录 %s 失败: %w", dir, err)
		}
		removed++
	}

	return removed, nonEmpty, nil
}

// notifyUninstalledLeftovers sends a reminder about non-empty leftover
// directories of uninstalled apps, throttled by a cooldown so scheduled runs
// inside the window do not repeat the notification. The cooldown is only
// recorded on a successful send: with no channel configured (or a failed
// delivery) the next run retries instead of waiting out the window.
func notifyUninstalledLeftovers(nonEmpty map[string]string) {
	uninstalledNotifyMu.Lock()
	if !lastUninstalledNotify.IsZero() && time.Since(lastUninstalledNotify) < uninstalledNotifyCooldown {
		uninstalledNotifyMu.Unlock()
		return
	}
	uninstalledNotifyMu.Unlock()

	var b strings.Builder
	b.WriteString("以下已卸载应用存在非空残留目录，未自动删除：\n\n")
	apps := make([]string, 0, len(nonEmpty))
	for app := range nonEmpty {
		apps = append(apps, app)
	}
	sort.Strings(apps)
	for _, app := range apps {
		fmt.Fprintf(&b, "- **%s**：%s\n", app, nonEmpty[app])
	}
	b.WriteString("\n请到「日志清理」的残留清理功能确认处理。")

	detailed := notify.SendNotifyDetailed("卸载应用残留提醒", b.String())

	// 只有「明确失败」的渠道才值得重试：结果未知（超时等）可能已经送达，
	// 重试会造成重复消息；全部送达才推进冷却时间戳。
	if detailed.HasRetryable() {
		slog.Warn("uninstalled leftover notification had failed channels, will retry next run",
			"summary", detailed.Summary())
		return
	}
	if !detailed.AllDelivered() {
		// 存在结果未知的渠道：不重试，但也不推进冷却以免彻底丢失。
		slog.Warn("uninstalled leftover notification outcome uncertain, not retrying",
			"summary", detailed.Summary())
		return
	}

	uninstalledNotifyMu.Lock()
	lastUninstalledNotify = time.Now()
	uninstalledNotifyMu.Unlock()
}

// CleanLogFiles cleans log files based on criteria.
func CleanLogFiles(options types.CleanLogOptions) (types.CleanLogResult, error) {
	result := types.CleanLogResult{}
	var cutoffTime time.Time
	if options.Days != nil {
		cutoffTime = time.Now().AddDate(0, 0, -*options.Days)
	}

	// Inventory every configured directory before changing anything. If a later
	// scan fails, abort with zero files modified rather than partially cleaning
	// earlier directories and reporting an incomplete operation.
	var filesToClean []string
	seen := make(map[string]struct{})
	for _, dir := range config.Get().LogDirs {
		normalizedDir := utils.SafePath(dir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
			continue
		}

		files, err := findFiles(normalizedDir, func(name string) bool {
			switch {
			case options.Action == "delete":
				return isArchiveFile(name) || isLogFile(name)
			case options.Action == "truncate" && options.Days != nil:
				return isLogFile(name) && !isArchiveFile(name)
			case options.Days != nil:
				return isArchiveFile(name)
			default:
				return isLogFile(name)
			}
		}, 10000)
		if err != nil {
			return result, fmt.Errorf("扫描待清理目录 %s 失败，未执行清理: %w", normalizedDir, err)
		}
		for _, file := range files {
			if _, ok := seen[file]; ok {
				continue
			}
			seen[file] = struct{}{}
			filesToClean = append(filesToClean, file)
		}
	}

	for _, file := range filesToClean {
		info, err := os.Stat(file)
		if err != nil {
			if !os.IsNotExist(err) {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: 无法读取文件状态: %s", file, err.Error()))
			}
			continue
		}

		if options.Action == "truncate" && options.ThresholdBytes != nil &&
			info.Size() < *options.ThresholdBytes {
			continue
		}
		if options.Days != nil && info.ModTime().After(cutoffTime) {
			continue
		}

		if options.Action == "delete" {
			if err := os.Remove(file); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", file, err.Error()))
			} else {
				result.Cleaned++
			}
		} else if options.Action == "truncate" {
			if err := os.WriteFile(file, []byte{}, 0644); err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", file, err.Error()))
			} else {
				result.Cleaned++
			}
		}
	}

	if len(result.Errors) > 0 {
		return result, fmt.Errorf("清理未完整完成，存在 %d 个文件操作错误", len(result.Errors))
	}
	return result, nil
}

// appDirsToClean are the app-data roots scanned for empty leftover dirs.
// FIX(bug 31): @appcenter (the app store itself) is intentionally excluded —
// its per-app entries are system bookkeeping, not removable leftovers.
var appDirsToClean = []string{
	"/vol1/@appconf",
	"/vol1/@appdata",
	"/vol1/@apphome",
	"/vol1/@appmeta",
	"/vol1/@apptemp",
	"/vol1/@appshare",
}

func isDirEmpty(dirPath string) bool {
	f, err := os.Open(dirPath)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err != nil // directory is empty if ReadDirNames returns an error
}

func removeEmptyDirsRecursively(dirPath string, removedDirs *[]string) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			removeEmptyDirsRecursively(filepath.Join(dirPath, entry.Name()), removedDirs)
		}
	}

	if isDirEmpty(dirPath) {
		if err := os.Remove(dirPath); err == nil {
			*removedDirs = append(*removedDirs, dirPath)
		}
	}
}

// CleanEmptyAppDirs removes empty directories of uninstalled applications.
func CleanEmptyAppDirs() (map[string]interface{}, error) {
	result := map[string]interface{}{
		"cleaned": 0,
		"dirs":    []string{},
		"errors":  []string{},
	}

	installedApps, err := getInstalledApps()
	if err != nil {
		// FIX(bug 3): cannot determine the installed set — abort instead of
		// removing directories of possibly-installed apps.
		result["errors"] = []string{fmt.Sprintf("无法获取已安装应用列表，已取消清理: %s", err.Error())}
		return result, err
	}
	installedSet := make(map[string]bool)
	for _, app := range installedApps {
		installedSet[app] = true
	}

	var dirs []string
	var errs []string

	for _, baseDir := range appDirsToClean {
		normalizedDir := utils.SafePath(baseDir)
		if normalizedDir == "" {
			continue
		}
		if _, err := os.Stat(normalizedDir); os.IsNotExist(err) {
			continue
		}

		entries, err := os.ReadDir(normalizedDir)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %s", baseDir, err.Error()))
			continue
		}

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			appName := entry.Name()
			// FIX(bug 31): never touch reserved/system dirs (logmanager, home,
			// System, dot-files/@-prefixed entries) — the same protection
			// recycle.go's isReservedAppDir applies. Without it, an empty
			// "logmanager" or dot-directory under an @app* root could be
			// removed as though it were a leftover app.
			if isReservedAppDir(appName) {
				continue
			}
			if installedSet[appName] {
				continue
			}

			appDirPath := filepath.Join(normalizedDir, appName)
			var removedDirs []string
			removeEmptyDirsRecursively(appDirPath, &removedDirs)

			if _, err := os.Stat(appDirPath); os.IsNotExist(err) {
				dirs = append(dirs, appDirPath)
			} else if len(removedDirs) > 0 {
				dirs = append(dirs, removedDirs...)
			}
		}
	}

	result["cleaned"] = len(dirs)
	result["dirs"] = dirs
	result["errors"] = errs
	return result, nil
}
