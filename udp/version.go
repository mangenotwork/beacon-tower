package udp

// version 是 udp 模块版本。v0.1.0 对应「可信」重构：
// 并发安全 / 生命周期 / AEAD 线格式 / 实例级积压与去重 / 错误返回。
var version = "v0.1.0"

func Version() string {
	return version
}
