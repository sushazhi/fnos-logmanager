package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// 打包“成功”不等于包可用：实测 fnpack 1.3.4 在临时目录不可用时，会以退出码 0
// 写出一个 32 字节的空 tar.gz（gzip 空流），而构建器过去只检查文件是否存在，
// 于是空包被当成成功产物发出去。这里在构建结束时做结构校验，缺件/空包直接失败。
const (
	// 正常包 20 MB 以上；1 MiB 只用来兜住空包和明显截断。
	minFpkSize = 1 << 20
	// app.tgz 里两个 linux 服务端二进制未压缩合计约 55 MiB；低于 20 MiB
	// 说明二进制没进包（-skip-server 用错目录、编译被跳过又没复用成功等）。
	minAppPayload = 20 << 20
)

// requiredPkgEntries 是 fpk 顶层必须存在的条目（fnOS 安装/升级/卸载都会用到）。
var requiredPkgEntries = []string{
	"app.tgz",
	"manifest",
	"cmd/main",
	"cmd/install_init",
	"cmd/install_callback",
	"cmd/uninstall_init",
	"cmd/uninstall_callback",
	"cmd/upgrade_init",
	"cmd/upgrade_callback",
	"cmd/config_init",
	"cmd/config_callback",
	"config/privilege",
	"config/resource",
	"wizard/install",
	"wizard/uninstall",
	"wizard/upgrade",
	"ICON.PNG",
	"ICON_256.PNG",
}

// requiredAppEntries 是 app.tgz 里必须存在的条目。
var requiredAppEntries = []string{
	"server/logmanager-server-amd64",
	"server/logmanager-server-arm64",
	"ui/index.html",
	"ui/config",
}

// fpkScan 是一次扫描的结果：顶层条目、manifest 内容、app.tgz 的条目与未压缩体积。
type fpkScan struct {
	pkgNames   map[string]bool
	appNames   map[string]bool
	manifest   []byte
	appPayload int64
}

// scanTarGz 遍历一个 gzip tar 流，收集条目名并累计普通文件的未压缩体积。
func scanTarGz(r io.Reader, names map[string]bool) (payload int64, err error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, fmt.Errorf("不是合法的 gzip 流: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("不是合法的 tar 流: %w", err)
		}
		names[strings.TrimSuffix(h.Name, "/")] = true
		if h.Typeflag == tar.TypeReg {
			payload += h.Size
		}
	}
	return payload, nil
}

// scanFpk 打开 fpk 一次，收集顶层条目、manifest 与 app.tgz 的内容清单。
func scanFpk(fpk string) (*fpkScan, error) {
	f, err := os.Open(fpk)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("产物不是合法的 gzip: %w", err)
	}
	defer gz.Close()

	res := &fpkScan{pkgNames: map[string]bool{}, appNames: map[string]bool{}}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("产物不是合法的 tar: %w", err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		res.pkgNames[name] = true

		switch name {
		case "manifest":
			// manifest 很小，限读 1 MiB 防脏包撑爆内存。
			b, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return nil, fmt.Errorf("读取包内 manifest 失败: %w", err)
			}
			res.manifest = b
		case "app.tgz":
			res.appPayload, err = scanTarGz(tr, res.appNames)
			if err != nil {
				return nil, fmt.Errorf("app.tgz 无效: %w", err)
			}
			// 嵌套读取可能提前结束，把当前条目剩余字节读完，外层 tar 才能继续。
			_, _ = io.Copy(io.Discard, tr)
		}
	}
	return res, nil
}

// verifyPackage 校验 fpk 是一个完整、可安装的包；任何一项不满足都返回错误。
func verifyPackage(fpk, version string) error {
	info, err := os.Stat(fpk)
	if err != nil {
		return fmt.Errorf("产物不存在: %w", err)
	}
	if info.Size() < minFpkSize {
		return fmt.Errorf(
			"产物只有 %d 字节（< %d KiB），是空包/截断包：通常是 fnpack 无法创建临时目录时仍以退出码 0 “打包成功”，"+
				"请检查 TEMP 是否可写且不在打包源目录内",
			info.Size(), minFpkSize>>10)
	}

	scan, err := scanFpk(fpk)
	if err != nil {
		return err
	}

	var missing []string
	for _, n := range requiredPkgEntries {
		if !scan.pkgNames[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("产物缺少必需条目: %s", strings.Join(missing, ", "))
	}

	want := regexp.MustCompile(`(?m)^version\s*=\s*` + regexp.QuoteMeta(version) + `\s*$`)
	if !want.Match(scan.manifest) {
		return fmt.Errorf("包内 manifest 版本与构建版本 %s 不一致", version)
	}

	missing = nil
	for _, n := range requiredAppEntries {
		if !scan.appNames[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("app.tgz 缺少必需条目: %s", strings.Join(missing, ", "))
	}
	if scan.appPayload < minAppPayload {
		return fmt.Errorf("app.tgz 未压缩内容仅 %.1f MiB（< %d MiB），服务端二进制很可能没进包",
			float64(scan.appPayload)/(1<<20), minAppPayload>>20)
	}
	return nil
}
