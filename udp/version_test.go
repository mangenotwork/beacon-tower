package udp

// 版本号是发布契约的一部分（ENG-05）：这里只校验格式与语义约束，
// 具体值由仓库根 VERSION 单源管理、由 versiongate 与 CI 校验，因此测试不硬编码版本值。

import (
	"regexp"
	"testing"
)

var semverPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.\-]+)?(?:\+[0-9A-Za-z.\-]+)?$`)

func TestVersionFormat(t *testing.T) {
	v := Version()
	if v == "" {
		t.Fatal("Version() 不应为空")
	}
	if !semverPattern.MatchString(v) {
		t.Fatalf("Version() = %q，不符合 SemVer（期望 vMAJOR.MINOR.PATCH）", v)
	}
	// v1.0.0 起进入 v1 主线：MAJOR 不应回退到 0。
	if v[1] != '1' && v[1] != '2' && v[1] != '3' && v[1] != '4' && v[1] != '5' &&
		v[1] != '6' && v[1] != '7' && v[1] != '8' && v[1] != '9' {
		t.Fatalf("Version() = %q：发布主线应 >= v1（不再回退到 v0）", v)
	}
}
