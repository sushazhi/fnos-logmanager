package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 固定临时目录的原因（两个都踩过坑）：
//  1. 系统临时目录（Windows 的 C:\Users\...\Temp）可能对子进程不可写，
//     fnpack 此时会以退出码 0 写出空包，go 则报 “Access is denied”；
//  2. 不能把临时目录放进打包源，否则 fnpack 复制打包源时会把临时目录一起
//     复制进去，形成递归自我复制。
//
// 因此默认固定在项目内的 .tmp-build/{ftmp,gotmp}，构建结束即可删除。
const buildTempRootName = ".tmp-build"

const (
	tempSubDir  = "ftmp"
	goTmpSubDir = "gotmp"
)

// tempLayout 记录本次构建使用的临时目录。
type tempLayout struct {
	Root  string
	Temp  string
	GoTmp string
}

// assertOutsideBuildSource 校验临时目录既不位于打包源内部，也不是打包源的祖先。
func assertOutsideBuildSource(path, buildDir, label string) error {
	full := filepath.Clean(path)
	src := filepath.Clean(buildDir)
	sep := string(os.PathSeparator)

	if full == src || strings.HasPrefix(full, src+sep) {
		return fmt.Errorf("%s 目录 %s 位于打包源 %s 内：fnpack 会把打包源复制进临时目录，导致递归自我复制", label, full, src)
	}
	if strings.HasPrefix(src, full+sep) {
		return fmt.Errorf("%s 目录 %s 是打包源 %s 的上级：复制打包源时会把临时目录一并卷进去", label, full, src)
	}
	return nil
}

// cleanStaleBuildDirs 清掉上次异常退出留下的 fnpack.build-* / go-build*。
func cleanStaleBuildDirs(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "fnpack.build-") || strings.HasPrefix(name, "go-build") {
			if err := os.RemoveAll(filepath.Join(dir, name)); err == nil {
				removed++
			}
		}
	}
	return removed
}

// prepareTempDirs 建目录、清残留、预检可写，并把 TEMP/TMP/GOTMPDIR 指向项目内目录。
// rootOverride 为空时使用 <project>/.tmp-build。
func prepareTempDirs(projectDir, buildDir, rootOverride string) (tempLayout, error) {
	root := rootOverride
	if strings.TrimSpace(root) == "" {
		root = filepath.Join(projectDir, buildTempRootName)
	}
	layout := tempLayout{
		Root:  root,
		Temp:  filepath.Join(root, tempSubDir),
		GoTmp: filepath.Join(root, goTmpSubDir),
	}

	for _, d := range []struct {
		path  string
		label string
	}{
		{layout.Temp, "TEMP"},
		{layout.GoTmp, "GOTMPDIR"},
	} {
		if err := assertOutsideBuildSource(d.path, buildDir, d.label); err != nil {
			return layout, err
		}
		if err := os.MkdirAll(d.path, 0o755); err != nil {
			return layout, fmt.Errorf("创建 %s 目录 %s 失败: %w", d.label, d.path, err)
		}
		cleanStaleBuildDirs(d.path)

		// 预检：本进程能在这里建目录。子进程仍可能被系统策略拦下，
		// 所以打包完成后还有产物结构校验兜底。
		probe, err := os.MkdirTemp(d.path, "probe-")
		if err != nil {
			return layout, fmt.Errorf("%s 目录 %s 不可写（%v）：fnpack / go 会在这里失败，请用 -tmp 指定可写目录", d.label, d.path, err)
		}
		_ = os.Remove(probe)
	}

	if err := os.Setenv("TEMP", layout.Temp); err != nil {
		return layout, err
	}
	if err := os.Setenv("TMP", layout.Temp); err != nil {
		return layout, err
	}
	if err := os.Setenv("GOTMPDIR", layout.GoTmp); err != nil {
		return layout, err
	}
	return layout, nil
}
