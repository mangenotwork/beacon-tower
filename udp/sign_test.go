package udp

// 签名生成与签名字典的 characterization 测试。

import (
	"strings"
	"testing"
)

func TestCreateSign(t *testing.T) {
	for i := 0; i < 100; i++ {
		sign := createSign()
		if len(sign) != 7 {
			t.Fatalf("createSign() 长度 = %d，期望 7", len(sign))
		}
		for _, r := range sign {
			if !strings.ContainsRune(SignLetterBytes, r) {
				t.Fatalf("createSign() 出现字符集外字符 %q: %q", r, sign)
			}
		}
	}
}

func TestSignStoreCheckGet(t *testing.T) {
	addr := "10.9.9.9:12345"
	SignStore(addr, "abcdefg")
	if !SignCheck(addr, "abcdefg") {
		t.Error("刚存储的签名应校验通过")
	}
	if SignCheck(addr, "gfedcba") {
		t.Error("错误签名不应校验通过")
	}
	if SignCheck("10.9.9.9:54321", "abcdefg") {
		t.Error("未存储的地址不应校验通过")
	}
	if got := SignGet(addr); got != "abcdefg" {
		t.Errorf("SignGet = %q，期望 %q", got, "abcdefg")
	}
	if got := SignGet("10.9.9.9:54321"); got != "" {
		t.Errorf("未存储的地址 SignGet 应为空，实际 %q", got)
	}
}
