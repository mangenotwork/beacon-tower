package udp

// v0.0.3 工具函数的 characterization 测试：名字补位、字节/整数转换、ID。

import (
	"testing"
	"time"
)

func TestFormatName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"ab", "ab     "},
		{"client", "client "},
		{"1234567", "1234567"},
		{"12345678", "12345678"}, // 超过 7 字节时 formatName 不报错，只是不补位
	}
	for _, tc := range cases {
		if got := formatName(tc.in); got != tc.want {
			t.Errorf("formatName(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

func TestInt64BytesRoundTrip(t *testing.T) {
	for _, v := range []int64{0, 1, -1, 1 << 20, -1 << 40, 1<<62 - 1} {
		b, err := int64ToBytes(v)
		if err != nil {
			t.Fatalf("int64ToBytes(%d): %v", v, err)
		}
		got, err := bytesToInt64(b)
		if err != nil {
			t.Fatalf("bytesToInt64: %v", err)
		}
		if got != v {
			t.Errorf("int64 往返不一致: got %d want %d", got, v)
		}
	}
}

func TestIntBytesRoundTrip(t *testing.T) {
	for _, v := range []int{0, 1, -1, 1 << 20} {
		b, err := intToBytes(v)
		if err != nil {
			t.Fatalf("intToBytes(%d): %v", v, err)
		}
		got, err := bytesToInt(b)
		if err != nil {
			t.Fatalf("bytesToInt: %v", err)
		}
		if got != v {
			t.Errorf("int 往返不一致: got %d want %d", got, v)
		}
	}
}

// TestID64SpacedUniqueness 只锁定「跨时钟 tick 生成时唯一」这一当前可工作行为；
// 同 tick 内的碰撞是已知缺陷，见 TestKnownBug_ID64BurstCollisions。
func TestID64SpacedUniqueness(t *testing.T) {
	seen := make(map[int64]struct{}, 10)
	for i := 0; i < 10; i++ {
		id, err := ID64()
		if err != nil {
			t.Fatalf("ID64() 返回错误: %v", err)
		}
		if _, ok := seen[id]; ok {
			t.Fatalf("间隔 25ms 生成的 ID 仍然重复: %d", id)
		}
		seen[id] = struct{}{}
		time.Sleep(25 * time.Millisecond)
	}
	if len(seen) != 10 {
		t.Fatalf("唯一 ID 数量 = %d，期望 10", len(seen))
	}
}
