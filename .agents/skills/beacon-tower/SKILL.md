---
name: beacon-tower
description: Use when writing, reviewing, debugging, or upgrading Go code that uses the beacon-tower UDP protocol library (github.com/mangenotwork/beacon-tower/udp) — client/server setup, Put/Notice/Get messaging, reliability settings (reconnect, backlog persistence, retransmission, deduplication), fragmentation, security (credentials, ACL, rate limit, rotation), and observability (Stats, events, Prometheus). Covers v1.0.0; v0.0.x is wire-incompatible.
whenToUse: Load before writing or changing code that imports github.com/mangenotwork/beacon-tower/udp, or when a task mentions UDP reporting/agent messaging with this library.
metadata:
  version: v1.0.0
  language: go
  module: github.com/mangenotwork/beacon-tower/udp
---

# beacon-tower 使用技能（给 AI Agent）

**它是什么**：一个 Go 库（零第三方依赖，Go 1.19+），在 UDP 上做了认证加密、ACK 确认、重传、积压持久化、消息分片重组与可嵌入的 `Start/Stop` 生命周期。你写的业务代码只负责「收到数据做什么」。

**关键约束先读**（写错会导致代码静默不工作）：

1. **默认凭据被拒绝**：`New*` 没配 `WithConnectCode` + `WithSecret`（≥16 字节）时返回 `ErrInsecureDefaults`。测试里显式加 `WithInsecureDefaults(true)`。
2. **`Put` 处理器必须返回 `error`**：`func(s *Servers, c *ClientInfo, body []byte) error`；返回非 nil → 客户端收到 `StatusHandlerError` 并**放弃这条消息**（不会重试）。
3. **`Get` 处理器必须注册在「被问的一方」**：服务端问客户端时，`c.GetHandleFunc(...)` 要注册在客户端上。
4. **客户端 `name` 唯一且 ≤7 字节**：同 `name` + 同 IP 的多进程会互相顶掉会话。
5. **投递语义是至少一次、不保证顺序**：业务 handler 不会重复执行（库按 `name+msgID` 去重），但你要保证 handler 幂等。
6. **单条消息 ≤ 64KiB**（`WithMaxMessage` 可调到 1MiB），超了返回 `ErrMessageTooLarge`；**双端 `maxDatagram`/`maxMessage`/`Compression` 必须一致**。
7. **积压落盘要显式开启**：`WithBacklogDir(dir)`，否则断网/重启不补发。
8. **`Notice` 的 ACK 不等于业务成功**：客户端先 ACK 再执行业务；`NoticeResult.Acked` 只表示送达。

## 60 秒心智模型

| 交互 | 谁发起 | 对端要 ACK | 适合 | API |
| --- | --- | --- | --- | --- |
| **Put** | 客户端 → 服务端 | 是 | 上报/采集（异步，结果看 `PutResultHandleFunc`） | `c.Put(label, []byte)` + `s.PutHandleFunc` |
| **Notice** | 服务端 → 客户端 | 是，逐节点 | 下发指令/配置、广播 | `s.Notice/NoticeAll/Set` + `c.NoticeHandleFunc` |
| **Get** | 双向都可 | 是（请求-响应） | 拉状态、一问一答（同步） | `c.Get` / `s.Get` + 对端 `GetHandleFunc` |

`label` 是处理器名字（相当于频道/方法名），收发两端按 label 对应。

## 最小可用代码

```go
// 服务端
s, err := udp.NewServers("0.0.0.0", 9000,
	udp.WithConnectCode("prod-code"),
	udp.WithSecret("a-16-byte-or-longer-secret"))
if err != nil {
	return err
}
if err := s.PutHandleFunc("report", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
	return nil // 返回 error 会让客户端放弃该消息
}); err != nil {
	return err
}
if err := s.GetHandleFunc("status", func(_ *udp.Servers, param []byte) (int, []byte) {
	return udp.HandlerOK, []byte("ok") // code 0 = 成功
}); err != nil {
	return err
}
if err := s.Start(); err != nil {
	return err
}
defer s.Stop() // 宿主负责生命周期；库不接管信号

// 客户端
c, err := udp.NewClient("127.0.0.1:9000",
	udp.WithName("node1"),
	udp.WithConnectCode("prod-code"),
	udp.WithSecret("a-16-byte-or-longer-secret"),
	udp.WithServerName("servers"), // 可选：校验服务端身份
	udp.WithBacklogDir("/var/lib/agent")) // 需要断网补发时
if err != nil {
	return err
}
if err := c.Start(); err != nil {
	return err
}
defer c.Stop()
```

## 按任务查文档（本技能内）

| 你的任务 | 读这个文件 |
| --- | --- |
| 查方法签名、参数、默认值、错误哨兵、Stats/Event 字段 | `references/api.md` |
| 写具体功能：上报、下发、问答、断线补发、大消息、嵌宿主、安全、监控 | `references/patterns.md` |
| 代码能编译但行为不对（连不上/积压不降/重复/超时/内存涨） | `references/troubleshooting.md` |
| 给使用本库的应用写单元/集成测试 | `references/testing.md` |
| 处理旧代码（v0.0.x）或判断能否升级 | `references/upgrade.md` |
| 人类视角的完整上手教程（可直接转述给用户） | 仓库 `docs/usage-guide.md` |
| 协议设计、包格式、完整 API 全表 | 仓库 `README.md` |

目录索引与维护约定见 `references/README.md`。

## 交付前自检（Agent 必做）

1. 代码能编译：`go build ./...`（若在工作区）或用 `go run` 的临时 module 验证。
2. 双端凭据与 `maxDatagram`/`maxMessage`/`Compression` 一致；客户端 `name` 唯一且 ≤7 字节。
3. 每个 `Put`/`Get`/`Notice` label 都在**正确的一端**注册了处理器。
4. `Put`/`Get` 的 `error` 都被处理（至少记录），没有 `_ = err` 静默丢弃关键错误。
5. 宿主的退出流程调用了 `Stop`/`StopContext`；库不接管信号。
6. 需要断线补发时配了 `WithBacklogDir`；需要顺序/不重复时按 `references/troubleshooting.md` 的语义说明处理。
7. 没有把库当成 TCP/RPC 长连接用；单条消息不超过 `maxMessage`。

## 不要做的事

- 不要修改库源码来适配业务；用 `Option` 与业务层编解码。
- 不要依赖未导出的内部符号（`wire*`、`assembler`、`packetEncoder` 等）——它们不是 API 承诺面。
- 不要在 handler 里做长耗时阻塞（它在收包 worker 内执行；慢 handler 会拖低吞吐甚至触发背压丢弃）。
- 不要把 `Notice` 当成「业务成功」的确认，也不要在业务侧重复做库已经做的 msgID 去重。
- 不要假设 `.agents/skills` 里的参考文件会被自动加载；需要时用文件读取工具**按需读取** `references/`。
