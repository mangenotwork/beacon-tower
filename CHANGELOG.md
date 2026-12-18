# Changelog

本文件记录 beacon-tower 的版本变更，格式参考 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号遵循 [Semantic Versioning](https://semver.org/lang/zh-CN/)。

**唯一版本源**是仓库根目录的 [VERSION](./VERSION) 文件；`udp/version.go`、`README.md` 的当前版本标记、
本文件的首个小节标题都由 `go run ./versiongate` 校验一致。发布新版本时执行：

```bash
echo "v1.1.0" > VERSION
go run ./versiongate -sync        # 回写 udp/version.go / README 标记 / 本文件首节标题
go run ./versiongate              # 校验（CI 同样执行）
# 提交后打标签并推送（库本体是子模块，必须打 udp/ 前缀标签）
git tag -a udp/v1.1.0 -m "udp/v1.1.0"
git tag -a v1.1.0 -m "v1.1.0"      # 根 module 仅含工具，可选
git push origin udp/v1.1.0 v1.1.0
```

## [1.0.0] - 2026-12-18

首个正式发布版本（v1 系列起点，开始遵守 SemVer 兼容承诺）。线格式与 v0.0.x **不兼容**，双端必须同时升级。

### 新增

- **线格式 v2**：30 字节包头（magic/version/command/flags/name/counter/payloadLen/fragIndex/fragTotal/msgID），
  AES-256-GCM（完整包头 + bootstrap 盐作 AAD），`SHA-256`→`HMAC-SHA256` 密钥派生，每包单调 `counter` 与 64 位重放窗口。
- **握手与双向认证**：`connectCode` + 16 字节 `client_nonce` 挑战-应答（均在 AEAD 内），服务端回显 nonce，
  客户端可选用 `WithServerName` 校验服务端身份；默认凭据构造即失败（`ErrInsecureDefaults`）。
- **消息分片与重组**：单条消息默认 ≤ 64 KiB（`WithMaxMessage`，上限 1 MiB）自动分片，按 `msgID` 重组；
  乱序/重复/缺片/超时/容量上限全部有界处理。
- **可靠性**：实例级积压（长度 + CRC32 + JSON 记录、原子 compact、fsync 可配）、独立补发循环
  （`WithDrainInterval`）、在线重传、服务端 `name+msgID` 去重（跨重连）、Notice 逐目标 ACK 与部分成功明细。
- **生命周期**：`Start`/`Run`/`Wait`/`Stop`（幂等）、`WaitContext`/`StopContext`，不接管信号、不 `os.Exit`。
- **安全**：每 IP 令牌桶限速（`WithRateLimit`）、握手应答防放大、IP（精确/CIDR v4+v6）与客户端名称黑白名单、
  `RotateSecret(grace)` / `RotateConnectCode` / 客户端 `RotateSecret`、凭据不落日志。
- **易用性 API**：Context 化（`PutContext`/`GetContext`/`PingContext`/`GetFromClientContext` 等）、
  handler 返回 `error` 与 `StatusCode`/`HandlerCode`/`RemoteError`、`PutResult` 回调、处理器可注销、
  `Set`（Put 回调里直接下发）、`GetFromClient`、`Ping`（`commandPing=0x6`）。
- **性能**：固定 worker + 有界队列（`WithQueueFullPolicy` 可配 Drop/Block 背压）、flate reader 池化、
  Notice 8 worker 扇出、`benchgate` benchmark 回归门禁。
- **可观测性**：`Stats()` 扩展（字节/重传/Get/Notice 结果/积压长度/在线数/RTT 指数桶近似分位）、
  `OnEvent` 事件 Hook（6 类事件）、`WithLogLevel`/`WithPacketTrace`/`StructuredLogger`、
  `Stats().PrometheusText(prefix)` 与 `_examples/metrics`。
- **示例**：`_examples/` 重写为单 module 可编译示例（basic / notice / security / embed / metrics），纳入 CI。

### 变更

- `ServersPutFunc` 签名由 `func(*Servers, *ClientInfo, []byte)` 变为返回 `error`。
- `Notice`/`NoticeAll` 返回 `(NoticeResult, error)`；`SealRetry` 改为 `*NoticeRetry`。
- `secret` 最短长度 8 → **16 字节**；`connectCode`/`secret` 默认值不再静默可用。
- 积压持久化需显式 `WithBacklogDir(dir)`，文件名固定为 `<name>.udb`，只扫描自身文件。

### 移除

- `tcp/` 空壳包（TRANS-01 决策，见 [docs/design-transport.md](./docs/design-transport.md)）。
- 包级全局状态（`signMap`/`backlog`/`GetDataMap`/`NoticeDataMap`）与导出的内部实现
  （`PacketEncoder`/`PacketDecrypt`/`DesECB*`/`Sign*`/`LogClose`/`BacklogLoad`/`ID64` 等）。
- DES-ECB 加密、明文签名头、`math/rand` 签名、库内信号接管与 `os.Exit`。

### 迁移

详见 [README.md](./README.md) 的「迁移指南：v0.0.3 → v1.0.0」。

## [0.0.3] - 2023-09（历史版本）

最后一个 v0.0.x 稳定版：15 字节明文签名头 + DES-ECB、包级全局状态、`Run` 接管信号。
仅作历史记录，不建议新项目使用。

## [0.0.2] - 2023-09（历史版本）

打包发布；Put 回调增加 `ClientInfo`。

## [0.0.1] - 2023-09（历史版本）

UDP 协议基础设计与实现、示例。
