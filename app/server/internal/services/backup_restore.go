package services

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sushazhi/fnos-logmanager/internal/config"
	"github.com/sushazhi/fnos-logmanager/internal/types"
	"github.com/sushazhi/fnos-logmanager/internal/utils"
	"golang.org/x/sys/unix"
)

// restoreMaxMembers caps how many tar members are enumerated in one pass so a
// pathological archive cannot pin the server in an endless scan.
const (
	restoreMaxMembers = 20000
	// Tar headers and extended metadata add bytes beyond the extracted payload.
	// Bound the private snapshot too, so a huge compressed/trailing input cannot
	// exhaust the host's temporary filesystem before the expanded-size check.
	restoreMaxArchiveOverhead int64 = 64 * 1024 * 1024
)

// restoreMu serializes restore operations: two concurrent restores writing the
// same targets would interleave half-written files.
var restoreMu sync.Mutex

// ValidateBackupFilePath validates that a path points to a .tar.gz file inside
// the configured backup base directory and returns the normalized path.
func ValidateBackupFilePath(backupPath string) (string, error) {
	safePath := utils.SafePath(backupPath)
	if safePath == "" {
		return "", fmt.Errorf("无效的备份路径")
	}
	cfg := config.Get()
	baseDir := cfg.Backup.BaseDir
	if !strings.HasSuffix(baseDir, string(os.PathSeparator)) {
		baseDir += string(os.PathSeparator)
	}
	if !strings.HasPrefix(safePath, baseDir) {
		return "", fmt.Errorf("备份文件不在备份目录下")
	}
	if !strings.HasSuffix(safePath, ".tar.gz") {
		return "", fmt.Errorf("只能是 .tar.gz 备份文件")
	}
	return safePath, nil
}

// mapTarMember maps a tar member name (backup-<ts>/vol1/@appdata/...) to its
// restore target path. It performs string-level tar-slip rejection before any
// filesystem check: only members rooted at a "backup-" segment are accepted,
// every remaining segment must be a plain name.
func mapTarMember(name string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	if name == "" || strings.Contains(name, `\`) || strings.Contains(name, "\x00") {
		return "", false
	}
	parts := strings.Split(name, "/")
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "backup-") ||
		strings.Contains(parts[0], "..") {
		return "", false
	}
	for _, seg := range parts[1:] {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "\x00") {
			return "", false
		}
	}
	return "/" + strings.Join(parts[1:], "/"), true
}

// safeRestoreTarget re-checks every existing path component for symlinks
// (IsSymlinkPath stops early when the leaf does not exist, which is the normal
// case when restoring a deleted file) and defers to IsAllowedPath for the
// directory whitelist.
func safeRestoreTarget(target string, allowedDirs []string) bool {
	if utils.SafePath(target) == "" {
		return false
	}
	parts := strings.Split(strings.Trim(target, "/"), "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = "/" + p
		} else {
			cur += "/" + p
		}
		info, err := os.Lstat(cur)
		if err != nil {
			// A missing component is expected for a new restore target. Any
			// other error (permission, I/O, stale mount) means we cannot prove
			// the path is safe, so fail closed instead of continuing.
			if os.IsNotExist(err) {
				break
			}
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return utils.IsAllowedPath(target, allowedDirs)
}

// validateBackupReader validates a private, seekable snapshot of the archive.
func validateBackupReader(f *os.File, maxBytes int64) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("备份文件不是有效的 gzip 归档")
	}
	// Bound the fully decompressed stream as well as regular-file payloads.
	// A gzip member may contain enormous trailing data or metadata even when
	// the tar payload itself is within maxBytes.
	maxExpandedBytes := maxBytes
	maxInt64 := int64(^uint64(0) >> 1)
	if maxExpandedBytes > maxInt64-restoreMaxArchiveOverhead {
		maxExpandedBytes = maxInt64
	} else {
		maxExpandedBytes += restoreMaxArchiveOverhead
	}
	readLimit := maxExpandedBytes
	if readLimit < maxInt64 {
		readLimit++ // One extra byte distinguishes an exact-limit stream from overflow.
	}
	limited := &io.LimitedReader{R: gz, N: readLimit}
	tr := tar.NewReader(limited)
	var totalBytes int64
	seen := 0
	for {
		hdr, nextErr := tr.Next()
		if nextErr == io.EOF {
			break
		}
		if nextErr != nil {
			_ = gz.Close()
			return fmt.Errorf("读取归档失败: %w", nextErr)
		}
		seen++
		if seen > restoreMaxMembers {
			_ = gz.Close()
			return fmt.Errorf("归档成员数超过上限 %d", restoreMaxMembers)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size < 0 || hdr.Size > maxBytes-totalBytes {
			_ = gz.Close()
			return fmt.Errorf("恢复内容超过大小限制")
		}
		totalBytes += hdr.Size
		if _, err := io.CopyN(io.Discard, tr, hdr.Size); err != nil {
			_ = gz.Close()
			return fmt.Errorf("读取归档成员 %s 失败: %w", hdr.Name, err)
		}
	}
	if _, err := io.Copy(io.Discard, limited); err != nil {
		_ = gz.Close()
		return fmt.Errorf("备份归档完整性校验失败: %w", err)
	}
	if limited.N == 0 {
		_ = gz.Close()
		return fmt.Errorf("备份归档解压内容超过大小限制")
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("关闭 gzip 校验流失败: %w", err)
	}
	return nil
}

// openValidatedBackupArchive copies the source to a private snapshot, validates
// it completely, then returns a reader over that exact snapshot. Source path
// replacement or concurrent writes cannot alter the bytes used for restore.
func openValidatedBackupArchive(safePath string, maxBytes int64) (*tar.Reader, *os.File, error) {
	src, err := openBackupFileNoFollow(safePath)
	if err != nil {
		return nil, nil, fmt.Errorf("安全打开备份文件失败: %w", err)
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil { return nil, nil, err }
	if !info.Mode().IsRegular() { return nil, nil, fmt.Errorf("备份路径必须是普通文件") }
	if maxBytes < 0 {
		return nil, nil, fmt.Errorf("无效的备份大小限制")
	}
	maxArchiveBytes := maxBytes
	maxInt64 := int64(^uint64(0) >> 1)
	if maxArchiveBytes > maxInt64-restoreMaxArchiveOverhead {
		maxArchiveBytes = maxInt64
	} else {
		maxArchiveBytes += restoreMaxArchiveOverhead
	}
	if info.Size() > maxArchiveBytes {
		return nil, nil, fmt.Errorf("备份文件超过归档大小限制")
	}
	snapshot, err := os.CreateTemp("", "logmanager-backup-snapshot-")
	if err != nil {
		return nil, nil, fmt.Errorf("创建备份快照失败: %w", err)
	}
	snapshotPath := snapshot.Name()
	defer os.Remove(snapshotPath)
	ok := false
	defer func() { if !ok { _ = snapshot.Close() } }()
	if err := snapshot.Chmod(0600); err != nil {
		return nil, nil, err
	}
	copyLimit := maxArchiveBytes
	if copyLimit < maxInt64 {
		copyLimit++ // Detect growth after Stat without permitting an unbounded copy.
	}
	copied, err := io.Copy(snapshot, io.LimitReader(src, copyLimit))
	if err != nil {
		return nil, nil, fmt.Errorf("创建备份快照失败: %w", err)
	}
	if copied > maxArchiveBytes {
		return nil, nil, fmt.Errorf("备份文件超过归档大小限制")
	}
	if err := snapshot.Sync(); err != nil {
		return nil, nil, err
	}
	if err := validateBackupReader(snapshot, maxBytes); err != nil {
		return nil, nil, err
	}
	if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	gz, err := gzip.NewReader(snapshot)
	if err != nil {
		return nil, nil, fmt.Errorf("备份文件不是有效的 gzip 归档")
	}
	ok = true
	return tar.NewReader(gz), snapshot, nil
}

// PreviewBackup lists the file contents of a backup archive and where each
// member would be restored to, without touching the filesystem.
func PreviewBackup(backupPath string, maxEntries int) (*types.BackupPreview, error) {
	safePath, err := ValidateBackupFilePath(backupPath)
	if err != nil {
		return nil, err
	}

	cfg := config.Get()
	maxTotal := cfg.Backup.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = 2 * 1024 * 1024 * 1024
	}
	tr, f, err := openValidatedBackupArchive(safePath, maxTotal)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if maxEntries <= 0 {
		maxEntries = 200
	}
	maxEntries = utils.Clamp(maxEntries, 1, 1000)

	preview := &types.BackupPreview{
		BackupPath: safePath,
		Entries:    []types.BackupPreviewEntry{},
	}

	seen := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取归档失败: %w", err)
		}
		seen++
		if seen > restoreMaxMembers {
			preview.Truncated = true
			break
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		target, ok := mapTarMember(hdr.Name)
		if !ok || strings.HasPrefix(target, cfg.Backup.BaseDir+"/") {
			preview.DeniedFiles++
			continue
		}
		allowed := safeRestoreTarget(target, cfg.LogDirs)
		entry := types.BackupPreviewEntry{
			Name:          hdr.Name,
			TargetPath:    target,
			Size:          hdr.Size,
			SizeFormatted: utils.FormatBytes(hdr.Size),
			Exists:        fileExists(target),
			Denied:        !allowed,
		}
		if !allowed {
			preview.DeniedFiles++
		}
		preview.TotalFiles++
		preview.TotalSize += hdr.Size
		if len(preview.Entries) < maxEntries {
			preview.Entries = append(preview.Entries, entry)
		} else {
			preview.Truncated = true
		}
	}

	preview.TotalSizeFormatted = utils.FormatBytes(preview.TotalSize)
	return preview, nil
}

// RestoreBackup extracts a backup archive back to the original paths. Targets
// outside the configured log dirs, symlinks and non-regular members are
// refused; existing files are skipped unless opts.Overwrite is set.
func RestoreBackup(backupPath string, opts types.RestoreOptions) (*types.RestoreResult, error) {
	if !restoreMu.TryLock() {
		return nil, fmt.Errorf("恢复正在进行中，请稍后再试")
	}
	defer restoreMu.Unlock()

	safePath, err := ValidateBackupFilePath(backupPath)
	if err != nil {
		return nil, err
	}

	cfg := config.Get()
	maxTotal := cfg.Backup.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = 2 * 1024 * 1024 * 1024
	}
	tr, f, err := openValidatedBackupArchive(safePath, maxTotal)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	result := &types.RestoreResult{
		Errors:  []string{},
		Details: []types.RestoreItemResult{},
	}
	addDetail := func(path, status, message string) {
		result.Details = append(result.Details, types.RestoreItemResult{
			Path: path, Status: status, Message: message,
		})
	}

	var totalBytes int64
	seen := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("读取归档失败: %v", err))
			break
		}
		seen++
		if seen > restoreMaxMembers {
			result.Errors = append(result.Errors, "归档成员数超过上限，已中止")
			break
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size < 0 || hdr.Size > maxTotal-totalBytes {
			result.Errors = append(result.Errors, "恢复内容超过大小限制，已中止")
			break
		}
		// Count every regular member, including skipped/failed targets. Otherwise
		// an archive can bypass the limit by filling it with disallowed entries.
		totalBytes += hdr.Size

		target, ok := mapTarMember(hdr.Name)
		if !ok {
			result.Skipped++
			addDetail(hdr.Name, "skipped", "不支持的归档成员")
			continue
		}
		if strings.HasPrefix(target, cfg.Backup.BaseDir+"/") {
			result.Skipped++
			addDetail(target, "skipped", "目标在备份目录内")
			continue
		}
		if !safeRestoreTarget(target, cfg.LogDirs) {
			result.Skipped++
			addDetail(target, "skipped", "目标不在允许的日志目录内")
			continue
		}
		if !opts.Overwrite && fileExists(target) {
			result.Skipped++
			addDetail(target, "skipped", "目标已存在")
			continue
		}

		// Keep a directory descriptor open from validation through publication.
		// Every component is opened with O_NOFOLLOW, so replacing a checked
		// parent with a symlink cannot redirect the restore outside this tree.
		parentFD, leaf, err := openRestoreParent(target, cfg.LogDirs)
		if err != nil {
			result.Failed++
			addDetail(target, "failed", "安全打开目标目录失败: "+err.Error())
			result.Errors = append(result.Errors, target+": "+err.Error())
			continue
		}

		tmpName, tmp, err := createRestoreTemp(parentFD)
		if err != nil {
			_ = unix.Close(parentFD)
			result.Failed++
			addDetail(target, "failed", "创建临时文件失败: "+err.Error())
			result.Errors = append(result.Errors, target+": "+err.Error())
			continue
		}
		copyErr := func() error {
			if err := tmp.Chmod(0644); err != nil {
				return err
			}
			_, err := io.CopyN(tmp, tr, hdr.Size)
			if err != nil {
				return err
			}
			return tmp.Sync()
		}()
		closeErr := tmp.Close()
		if copyErr != nil || closeErr != nil {
			_ = unix.Unlinkat(parentFD, tmpName, 0)
			_ = unix.Close(parentFD)
			result.Failed++
			msg := "写入失败"
			if copyErr != nil {
				msg = "写入失败: " + copyErr.Error()
			} else {
				msg = "关闭文件失败: " + closeErr.Error()
			}
			addDetail(target, "failed", msg)
			result.Errors = append(result.Errors, target+": "+msg)
			continue
		}

		if opts.Overwrite {
			err = unix.Renameat(parentFD, tmpName, parentFD, leaf)
		} else {
			err = unix.Linkat(parentFD, tmpName, parentFD, leaf, 0)
			_ = unix.Unlinkat(parentFD, tmpName, 0)
		}
		_ = unix.Close(parentFD)
		if err != nil {
			result.Failed++
			addDetail(target, "failed", "发布恢复文件失败: "+err.Error())
			result.Errors = append(result.Errors, target+": "+err.Error())
			continue
		}

		result.Restored++
		addDetail(target, "restored", "")
	}

	return result, nil
}

// openRestoreDir walks an absolute path from / using directory descriptors.
// O_NOFOLLOW on every component rejects symlink swaps at each level.
func openRestoreDir(path string, create bool) (int, error) {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return -1, fmt.Errorf("目标目录必须是绝对路径")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr == unix.ENOENT && create {
			if mkErr := unix.Mkdirat(fd, part, 0755); mkErr != nil && mkErr != unix.EEXIST {
				_ = unix.Close(fd)
				return -1, mkErr
			}
			next, openErr = unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if openErr != nil {
			_ = unix.Close(fd)
			return -1, openErr
		}
		_ = unix.Close(fd)
		fd = next
	}
	return fd, nil
}

func openBackupFileNoFollow(path string) (*os.File, error) {
	parentFD, err := openRestoreDir(filepath.Dir(filepath.Clean(path)), false)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parentFD)
	fd, err := unix.Openat(parentFD, filepath.Base(path), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if statErr != nil { return nil, statErr }
		return nil, fmt.Errorf("备份路径必须是普通文件")
	}
	return f, nil
}

func openRestoreParent(target string, allowedDirs []string) (int, string, error) {
	cleanTarget := filepath.Clean(target)
	for _, allowed := range allowedDirs {
		root := filepath.Clean(allowed)
		rel, err := filepath.Rel(root, cleanTarget)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
			continue
		}
		fd, err := openRestoreDir(filepath.Dir(cleanTarget), true)
		if err != nil {
			return -1, "", err
		}
		return fd, filepath.Base(cleanTarget), nil
	}
	return -1, "", fmt.Errorf("目标不在允许目录内")
}

func createRestoreTemp(parentFD int) (string, *os.File, error) {
	for attempt := 0; attempt < 10; attempt++ {
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", nil, err
		}
		name := ".logmanager-restore-" + hex.EncodeToString(random[:])
		fd, err := unix.Openat(parentFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err == unix.EEXIST {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		return name, os.NewFile(uintptr(fd), name), nil
	}
	return "", nil, fmt.Errorf("无法分配唯一临时文件名")
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
