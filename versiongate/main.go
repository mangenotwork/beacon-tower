// Command versiongate 校验仓库内版本号是否统一，支持从单一版本源回写。
//
// 唯一版本源：仓库根目录的 VERSION 文件（内容形如 `v1.0.0`）。
// 依赖它的位置必须与之一致，否则 CI 失败：
//   - udp/version.go 中的 `var version = "..."`（库对外 Version()）
//   - README.md 顶部「当前版本：**vX.Y.Z**」标记行
//   - README.md 迁移指南标题「## 迁移指南：v0.0.3 → vX.Y.Z」
//   - CHANGELOG.md 首个版本小节标题「## [vX.Y.Z]」
//
// 用法：
//
//	go run ./versiongate             # 校验，不一致时非零退出
//	go run ./versiongate -sync       # 从 VERSION 回写 udp/version.go / README / CHANGELOG 的标记位置
//	go run ./versiongate -sync -v v1.2.0  # 先更新 VERSION 为指定版本，再回写各处
//	go run ./versiongate -tags       # 额外检查 git tag 是否已创建（仅提示，不影响退出码）
//
// 只使用标准库，属于仓库根 module 的维护工具（与 benchgate 同类），库本体不依赖它。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// semverRe 匹配 vMAJOR.MINOR.PATCH（允许 prerelease/build 后缀，便于将来做 v1.1.0-rc.1）。
var semverRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.\-]+)?(?:\+[0-9A-Za-z.\-]+)?$`)

var (
	udpVersionRe   = regexp.MustCompile(`var version = "([^"]*)"`)
	readmeCurRe    = regexp.MustCompile("当前版本：\\*\\*(v[0-9.]+(?:-[0-9A-Za-z.-]+)?)\\*\\*")
	readmeMigrRe   = regexp.MustCompile(`## 迁移指南：(v[0-9.]+) → (v[0-9.]+)`)
	changelogHdrRe = regexp.MustCompile(`## \[([0-9.]+(?:-[0-9A-Za-z.\-]+)?)\]`)
)

type check struct {
	file    string
	what    string
	actual  string
	want    string
	ok      bool
	pattern string // 用于 -sync 的替换正则（含捕获组 1）
}

func main() {
	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "versiongate: 无法定位仓库根目录: %v\n", err)
		os.Exit(1)
	}

	sync := false
	tagsOnly := false
	var newVersion string
	for _, arg := range os.Args[1:] {
		switch {
		case arg == "-sync":
			sync = true
		case arg == "-tags":
			tagsOnly = true
		case strings.HasPrefix(arg, "-v="):
			newVersion = strings.TrimPrefix(arg, "-v=")
		case arg == "-v":
			fmt.Fprintln(os.Stderr, "versiongate: 请使用 -v=v1.2.3 形式")
			os.Exit(2)
		case strings.HasPrefix(arg, "-v"):
			newVersion = strings.TrimPrefix(arg, "-v")
		default:
			fmt.Fprintf(os.Stderr, "versiongate: 未知参数 %q\n", arg)
			os.Exit(2)
		}
	}

	if newVersion != "" && !strings.HasPrefix(newVersion, "v") {
		newVersion = "v" + newVersion
	}
	if newVersion != "" && !semverRe.MatchString(newVersion) {
		fmt.Fprintf(os.Stderr, "versiongate: %q 不是合法版本号（期望 vMAJOR.MINOR.PATCH）\n", newVersion)
		os.Exit(2)
	}

	version, err := readVersionFile(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "versiongate: %v\n", err)
		os.Exit(1)
	}

	if newVersion != "" {
		if !sync {
			fmt.Fprintln(os.Stderr, "versiongate: -v=... 必须与 -sync 一起使用")
			os.Exit(2)
		}
		if err := writeFile(filepath.Join(root, "VERSION"), newVersion); err != nil {
			fmt.Fprintf(os.Stderr, "versiongate: 更新 VERSION 失败: %v\n", err)
			os.Exit(1)
		}
		version = newVersion
		fmt.Printf("versiongate: VERSION 已更新为 %s\n", version)
	}

	if tagsOnly {
		checkTags(root, version)
		return
	}

	checks := collectChecks(root, version)
	if sync {
		updated, err := applySync(root, checks, version)
		if err != nil {
			fmt.Fprintf(os.Stderr, "versiongate: 回写失败: %v\n", err)
			os.Exit(1)
		}
		for _, f := range updated {
			fmt.Printf("versiongate: 已回写 %s\n", f)
		}
		checks = collectChecks(root, version)
	}

	bad := 0
	fmt.Printf("versiongate: 权威版本 %s（来源 VERSION）\n", version)
	for _, c := range checks {
		if c.ok {
			fmt.Printf("  OK   %-22s %-34s %s\n", c.file, c.what, c.actual)
			continue
		}
		bad++
		fmt.Printf("  FAIL %-22s %-34s got=%q want=%q\n", c.file, c.what, c.actual, c.want)
	}
	if bad > 0 {
		fmt.Fprintf(os.Stderr, "versiongate: %d 处版本不一致；发布前请更新 VERSION 并执行 `go run ./versiongate -sync`\n", bad)
		os.Exit(1)
	}
	fmt.Println("versiongate: 版本一致")
	checkTags(root, version)
}

// findRepoRoot 从当前目录向上查找同时含 go.mod 与 VERSION 的目录。
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "VERSION")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("向上未找到含 go.mod 与 VERSION 的目录")
		}
		dir = parent
	}
}

func readVersionFile(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "VERSION"))
	if err != nil {
		return "", fmt.Errorf("读取 VERSION 失败: %w", err)
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("VERSION 内容为空")
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semverRe.MatchString(v) {
		return "", fmt.Errorf("VERSION 内容 %q 不是合法版本号（期望 vMAJOR.MINOR.PATCH）", v)
	}
	return v, nil
}

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}

// collectChecks 收集所有版本一致性检查项。文件缺失视为失败项（README/CHANGELOG 必须存在）。
func collectChecks(root, want string) []check {
	trimmedWant := strings.TrimPrefix(want, "v")
	checks := make([]check, 0, 4)

	// 1) udp/version.go
	{
		path := filepath.Join(root, "udp", "version.go")
		c := check{file: "udp/version.go", what: `var version = "..."`, want: want, pattern: `var version = "([^"]*)"`}
		if content, err := readFile(path); err == nil {
			if m := udpVersionRe.FindStringSubmatch(content); m != nil {
				c.actual = m[1]
				c.ok = m[1] == want
			}
		} else {
			c.actual = "<" + err.Error() + ">"
		}
		checks = append(checks, c)
	}

	// 2) README.md 当前版本标记
	{
		path := filepath.Join(root, "README.md")
		c := check{file: "README.md", what: "当前版本标记", want: want}
		if content, err := readFile(path); err == nil {
			if m := readmeCurRe.FindStringSubmatch(content); m != nil {
				c.actual = m[1]
				c.ok = m[1] == want
			} else {
				c.actual = "<缺少「当前版本：**vX.Y.Z**」标记>"
			}
		} else {
			c.actual = "<" + err.Error() + ">"
		}
		checks = append(checks, c)
	}

	// 3) README.md 迁移指南标题终点版本
	{
		path := filepath.Join(root, "README.md")
		c := check{file: "README.md", what: "迁移指南目标版本", want: want}
		if content, err := readFile(path); err == nil {
			if m := readmeMigrRe.FindStringSubmatch(content); m != nil {
				c.actual = fmt.Sprintf("%s -> %s", m[1], m[2])
				c.ok = m[2] == want
			} else {
				c.actual = "<缺少「## 迁移指南：vX → vY」标题>"
			}
		} else {
			c.actual = "<" + err.Error() + ">"
		}
		checks = append(checks, c)
	}

	// 4) CHANGELOG.md 首个版本小节
	{
		path := filepath.Join(root, "CHANGELOG.md")
		c := check{file: "CHANGELOG.md", what: "首个小节版本", want: trimmedWant}
		if content, err := readFile(path); err == nil {
			if m := changelogHdrRe.FindStringSubmatch(content); m != nil {
				c.actual = m[1]
				c.ok = m[1] == trimmedWant
			} else {
				c.actual = "<缺少「## [X.Y.Z]」小节>"
			}
		} else {
			c.actual = "<" + err.Error() + ">"
		}
		checks = append(checks, c)
	}

	return checks
}

// applySync 把权威版本回写到各标记位置，返回被修改的文件列表。
func applySync(root string, checks []check, want string) ([]string, error) {
	trimmed := strings.TrimPrefix(want, "v")
	var updated []string

	path := filepath.Join(root, "udp", "version.go")
	content, err := readFile(path)
	if err != nil {
		return nil, err
	}
	newContent := regexp.MustCompile(`var version = "[^"]*"`).ReplaceAllString(content, fmt.Sprintf(`var version = %q`, want))
	if newContent != content {
		if err := writeFile(path, newContent); err != nil {
			return nil, err
		}
		updated = append(updated, "udp/version.go")
	}

	readmePath := filepath.Join(root, "README.md")
	content, err = readFile(readmePath)
	if err != nil {
		return nil, err
	}
	newContent = readmeCurRe.ReplaceAllString(content, "当前版本：**"+want+"**")
	newContent = readmeMigrRe.ReplaceAllString(newContent, "## 迁移指南：v0.0.3 → "+want)
	if newContent != content {
		if err := writeFile(readmePath, newContent); err != nil {
			return nil, err
		}
		updated = append(updated, "README.md")
	}

	changelogPath := filepath.Join(root, "CHANGELOG.md")
	content, err = readFile(changelogPath)
	if err != nil {
		return nil, err
	}
	newContent = changelogHdrRe.ReplaceAllString(content, "## ["+trimmed+"]")
	if newContent != content {
		if err := writeFile(changelogPath, newContent); err != nil {
			return nil, err
		}
		updated = append(updated, "CHANGELOG.md")
	}

	return updated, nil
}

// checkTags 检查子模块 tag 是否存在；仅提示（tag 属发布步骤，不影响 CI 退出码）。
func checkTags(root, version string) {
	out, err := exec.Command("git", "-C", root, "tag", "--list").Output()
	if err != nil {
		fmt.Printf("versiongate: 跳过 tag 检查（git 不可用: %v）\n", err)
		return
	}
	tags := strings.Fields(string(out))
	sort.Strings(tags)
	wantSub := "udp/" + version
	wantRoot := version
	hasSub, hasRoot := false, false
	for _, t := range tags {
		if t == wantSub {
			hasSub = true
		}
		if t == wantRoot {
			hasRoot = true
		}
	}
	if !hasSub {
		fmt.Printf("versiongate: [提示] 未见子模块 tag %s；发布时需 `git tag -a %s -m \"%s\"` 并 push\n", wantSub, wantSub, wantSub)
	}
	if !hasRoot {
		fmt.Printf("versiongate: [提示] 未见根 tag %s（根 module 仅含工具，可选）\n", wantRoot)
	}
	if hasSub && hasRoot {
		fmt.Printf("versiongate: tag 已就绪（%s 与 %s）\n", wantRoot, wantSub)
	}
}
