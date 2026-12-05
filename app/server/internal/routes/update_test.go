package routes

import "testing"

func TestParseManifestVersion(t *testing.T) {
	// 取自线上真实 manifest（经 gh.dpik.top 拉取），用于固定实际格式：key = value、LF 行尾
	live := "appname = logmanager\nversion = 0.8.2\ndisplay_name = 飞牛日志管理器\nplatform = all\n"
	if got := parseManifestVersion(live); got != "0.8.2" {
		t.Fatalf("线上内容解析错误: got %q", got)
	}

	cases := map[string]string{
		"version=1.2.3":                  "1.2.3",
		"version = 1.2.3\n":              "1.2.3",
		"# comment\nversion = 9.9.9\r\n": "9.9.9",
		"appname = logmanager\n":         "",
		"":                               "",
		"myversion = 1.0.0":              "",
		"display_name = version":         "",
	}
	for in, want := range cases {
		if got := parseManifestVersion(in); got != want {
			t.Errorf("输入 %q: got %q, want %q", in, got, want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		// x.y.z-r 的 r 是构建号：同一版本下数字更大的更新
		{"4.1.4-2", "4.1.4-1", 1},
		{"4.1.4-1", "4.1.4-2", -1},
		{"0.8.1-13", "0.8.1-9", 1},
		// 有构建号比无构建号新（0.8.1 升到 0.8.1-13 能收到更新提示）
		{"4.1.4-1", "4.1.4", 1},
		{"4.1.4", "4.1.4-1", -1},
		// 历史四段式与 x.y.z-r 等价：老装机的 0.8.1.12 能升到 0.8.1-13
		{"0.8.1-13", "0.8.1.12", 1},
		{"0.8.1.13", "0.8.1-13", 0},
		{"0.8.1.9", "0.8.1-13", -1},
		// 数字段优先于构建号
		{"0.8.2", "0.8.1-13", 1},
		{"0.8.1-13", "0.8.2", -1},
		{"0.7.129", "0.8.0", -1},
		// 前缀、空格、缺段
		{"v0.8.1-13", "0.8.1-13", 0},
		{" V0.8.1-13 ", "0.8.1-13", 0},
		{"1.2", "1.2.0", 0},
		// 非法输入不 panic，按 0 处理
		{"", "0.0.0", 0},
		{"versions", "0.0.0", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
