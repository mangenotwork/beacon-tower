package main

// versiongate 的单元测试（库本体不依赖该工具，仅 CI 使用）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeRepo 在临时目录里造一个最小仓库骨架（go.mod、VERSION、udp/version.go、README、CHANGELOG）。
func writeRepo(t *testing.T, version, udpVersion, readmeVersion, migrTarget, changelogVersion string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":         "module example\n\ngo 1.19\n",
		"VERSION":        version + "\n",
		"udp/version.go": "package udp\n\nvar version = \"" + udpVersion + "\"\n\nfunc Version() string { return version }\n",
		"README.md":      "# demo\n\n> 当前版本：**" + readmeVersion + "**\n\n## 迁移指南：v0.0.3 → " + migrTarget + "\n",
		"CHANGELOG.md":   "# Changelog\n\n## [" + changelogVersion + "] - 2026-12-18\n\n### 新增\n\n- x\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func TestReadVersionFile(t *testing.T) {
	dir := writeRepo(t, "v1.2.3", "v1.2.3", "v1.2.3", "v1.2.3", "1.2.3")
	v, err := readVersionFile(dir)
	if err != nil {
		t.Fatalf("readVersionFile: %v", err)
	}
	if v != "v1.2.3" {
		t.Fatalf("version = %q，期望 v1.2.3", v)
	}
}

func TestReadVersionFileNormalizesAndRejects(t *testing.T) {
	// 缺 v 前缀自动补上。
	dir := writeRepo(t, "2.0.0", "v2.0.0", "v2.0.0", "v2.0.0", "2.0.0")
	v, err := readVersionFile(dir)
	if err != nil || v != "v2.0.0" {
		t.Fatalf("缺 v 前缀应归一化为 v2.0.0，实际 %q err=%v", v, err)
	}

	// 非法版本号。
	bad := writeRepo(t, "not-a-version", "v1.0.0", "v1.0.0", "v1.0.0", "1.0.0")
	if _, err := readVersionFile(bad); err == nil {
		t.Fatal("非法 VERSION 应返回错误")
	}

	// 空内容。
	empty := writeRepo(t, " ", "v1.0.0", "v1.0.0", "v1.0.0", "1.0.0")
	if _, err := readVersionFile(empty); err == nil {
		t.Fatal("空 VERSION 应返回错误")
	}
}

func TestCollectChecksAllConsistent(t *testing.T) {
	dir := writeRepo(t, "v1.0.0", "v1.0.0", "v1.0.0", "v1.0.0", "1.0.0")
	checks := collectChecks(dir, "v1.0.0")
	if len(checks) != 4 {
		t.Fatalf("检查项 = %d，期望 4", len(checks))
	}
	for _, c := range checks {
		if !c.ok {
			t.Fatalf("%s/%s 应通过，actual=%q", c.file, c.what, c.actual)
		}
	}
}

func TestCollectChecksDetectsDrift(t *testing.T) {
	cases := []struct {
		name                         string
		udp, readme, migr, changelog string
		wantBad                      int
	}{
		{"udp 版本漂移", "v0.1.0", "v1.0.0", "v1.0.0", "1.0.0", 1},
		{"README 当前版本漂移", "v1.0.0", "v0.1.0", "v1.0.0", "1.0.0", 1},
		{"迁移目标漂移", "v1.0.0", "v1.0.0", "v0.1.0", "1.0.0", 1},
		{"CHANGELOG 漂移", "v1.0.0", "v1.0.0", "v1.0.0", "0.1.0", 1},
		{"全部漂移", "v0.1.0", "v0.1.0", "v0.1.0", "0.1.0", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRepo(t, "v1.0.0", tc.udp, tc.readme, tc.migr, tc.changelog)
			bad := 0
			for _, c := range collectChecks(dir, "v1.0.0") {
				if !c.ok {
					bad++
				}
			}
			if bad != tc.wantBad {
				t.Fatalf("不一致项 = %d，期望 %d", bad, tc.wantBad)
			}
		})
	}
}

func TestApplySyncRewritesAll(t *testing.T) {
	dir := writeRepo(t, "v2.0.0", "v0.1.0", "v0.1.0", "v0.1.0", "0.1.0")
	updated, err := applySync(dir, nil, "v2.0.0")
	if err != nil {
		t.Fatalf("applySync: %v", err)
	}
	if len(updated) != 3 {
		t.Fatalf("回写文件数 = %d，期望 3（udp/version.go、README、CHANGELOG）: %v", len(updated), updated)
	}
	bad := 0
	for _, c := range collectChecks(dir, "v2.0.0") {
		if !c.ok {
			bad++
			t.Logf("%s/%s 仍不一致: got=%q", c.file, c.what, c.actual)
		}
	}
	if bad != 0 {
		t.Fatalf("回写后仍有 %d 处不一致", bad)
	}

	// README 的其他内容与 CHANGELOG 历史小节不应被改写。
	readme, err := readFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	if !strings.Contains(readme, "# demo") {
		t.Fatal("回写破坏了 README 其他内容")
	}
	if strings.Count(readme, "v2.0.0") != 2 {
		t.Fatalf("README 中 v2.0.0 出现 %d 次，期望 2（当前版本标记 + 迁移目标）", strings.Count(readme, "v2.0.0"))
	}
}

func TestSemverPattern(t *testing.T) {
	valid := []string{"v1.0.0", "v0.1.2", "v12.34.56", "v1.0.0-rc.1", "v1.0.0+build.7"}
	for _, v := range valid {
		if !semverRe.MatchString(v) {
			t.Fatalf("%q 应被接受", v)
		}
	}
	invalid := []string{"1.0.0", "v1.0", "v1", "v1.0.0.0", "va.b.c", ""}
	for _, v := range invalid {
		if semverRe.MatchString(v) {
			t.Fatalf("%q 不应被接受", v)
		}
	}
}

func TestFindRepoRootFromSubdir(t *testing.T) {
	dir := writeRepo(t, "v1.0.0", "v1.0.0", "v1.0.0", "v1.0.0", "1.0.0")
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	sub := filepath.Join(dir, "udp")
	if err := os.Chdir(sub); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	defer func() {
		if err := os.Chdir(orig); err != nil {
			t.Errorf("恢复目录失败: %v", err)
		}
	}()
	root, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	if root != dir {
		t.Fatalf("root = %q，期望 %q", root, dir)
	}
}
