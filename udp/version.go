package udp

// version 是 udp 模块的语义化版本号（SemVer）。
//
// 【唯一版本源】仓库根目录的 VERSION 文件是唯一权威来源；本文件的字符串必须与之一致，
// 由 `go run ./versiongate`（CI 的 version gate 步骤）校验，发布时用
// `go run ./versiongate -sync` 从 VERSION 自动回写本文件，避免手工改漏。
//
// v1.0.0 是首个正式发布版本：包含「可信」重构（C1–C15）、线格式 v2 与消息分片重组
// （REL-05/06）、安全加固（SEC-01~09）、易用性与 API（DX-01~07）、性能与容量
// （PERF-01~05）、可观测性（OBS-01~04）与传输层决策（TRANS-01/02）。
// 自 v1.0.0 起对外 API 遵守 SemVer 兼容承诺（详见 CHANGELOG.md 与 README「版本策略」）。
var version = "v1.0.0"

// Version 返回当前库版本（形如 "v1.0.0"）。
func Version() string {
	return version
}
