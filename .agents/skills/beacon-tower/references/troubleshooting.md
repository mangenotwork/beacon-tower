# 排障与语义陷阱

## 先看错误类型

| 错误 | 含义 | 处理 |
| --- | --- | --- |
| `ErrInsecureDefaults` | 没配凭据 | 配 `WithConnectCode`+`WithSecret`（≥16B）；测试用 `WithInsecureDefaults(true)` |
| `ErrInvalidSecret` / `ErrInvalidName` / `ErrInvalidConnectCode` | 参数非法 | secret ≥16B；name ≤7B 且不含 `@`；code 非空 |
| `ErrNotConnected` | 还没握手 | 等 `Connected()`；`Start` 后立即发 Connect，通常毫秒级；连不上查凭据/ACL/网络 |
| `ErrTimeout` | Get/Ping 超时 | 查对端在线与 handler 注册；`WithGetTimeout` 调大 |
| `ErrNotFound` | 目标不在线 / label 未注册 | `OnLineTable()`；确认**对端**注册了该 label |
| `ErrRemoteError` | 对端返回非 0 状态/业务码 | `errors.As` 取 `Status`/`HandlerCode`；业务码通常不该重试 |
| `ErrNoticePartial` | 广播部分失败 | 看 `NoticeResult.Failed`，对失败节点重发 |
| `ErrMessageTooLarge` | 超 `maxMessage` | 拆消息或双端调大 `WithMaxMessage` |
| `ErrPacketTooLarge` | 单分片/数据报超 `maxDatagram` | 双端调大 `WithMaxDatagram` |
| `ErrBacklogFull` | 纯内存模式积压满 | 配 `WithBacklogDir` 或调大 `WithBacklogMemMax` |
| `ErrPersistence` | 落盘/读取失败 | 目录权限/磁盘；目录名不要与已有文件冲突 |
| `ErrHandlerExists` | 重复注册 label | 先 `Remove*HandleFunc` 或换 label |
| `ErrClosed` | 已 Stop | 生命周期结束后不要再调用 |
| `ErrAuthFailed` | AEAD/会话校验失败 | 凭据不一致或包被篡改；查 `Stats.AuthFailures` |
| `ErrVersionMismatch` | 对端线格式版本不同 | 双端库版本不一致，必须同时升级 |

## 症状 → 原因

| 症状 | 优先检查 | 常见原因 |
| --- | --- | --- |
| `Connected()` 一直 false | 服务端 `Stats().AuthFailures` | 凭据不一致；IP/名称 ACL 拒绝；端口/防火墙；服务端未 `Start` |
| `Put` 返回 nil 但服务端没收到 | 客户端 `BacklogLength`；服务端 `PacketsDropped` | label 未注册（回 `StatusBadRequest` 后客户端放弃）；队列满；单向网络不通 |
| 积压一直不降 | 服务端 `AuthFailures`、`GetTimeouts`、在线表 | handler 返回 error（放弃）；未握手；`ErrMessageTooLarge` 被丢弃 |
| 重复收到同一业务数据 | 是否多点注册了同一 label | 库保证「业务不重复执行」，但重复注册/自建重试会重复消费 |
| `Get` 总超时 | label 是否注册在**被问的一方** | 注册在了发起方（最常见错误）；handler 超过超时；包被丢 |
| `Notice` 返回 partial | `Failed` 明细里的 `name@addr` | 目标离线；目标未注册 notice label（仍 ACK，业务未执行） |
| 内存持续上涨 | `BacklogLength`、`OnlineClients`、接收速率 | 积压无上限增长（服务端慢/拒绝）；未开 `WithBacklogDir`；客户端心跳过长导致会话堆积 |
| CPU 偏高 | handler 耗时、`WithPacketTrace` | 收包 worker 被慢 handler 占住；开了 debug 轨迹；压缩开销 |
| 大消息偶发失败 | 双端 `maxDatagram/maxMessage/Compression` | 只改了一端；MTU 调小未同步 |
| 重启后未确认数据丢失 | 是否配 `WithBacklogDir`、是否调用 `Stop` | 未落盘；只依赖 SIGKILL（不可捕获） |
| 两个客户端互相顶掉 | 客户端 `name` 是否唯一 | 同 name 同 IP 的多进程冲突 |
| 升级后双端连不上 | 库版本 | 线格式 v0.0.x ↔ v1.0.0 不兼容，必须同时升级 |

## 语义陷阱（最容易被误判为 bug）

1. **`Put` 返回 nil ≠ 送达**：它只代表「已入队」。送达与否看服务端 handler 是否执行、`PutResult.HandleFunc` 的 `Status`、以及积压是否清空。
2. **`Acked` ≠ 业务成功**：客户端对 Notice 先 ACK 再执行业务；要业务结果请用 `Get`。
3. **handler 返回 error 后不再重试**：这是有意的（格式/业务错重试无意义）。若你想重试，请让 handler 成功返回并在自己的队列里重试。
4. **顺序不保证**：分片重传/网络乱序都可能乱序；需要顺序就在负载里带 seq 并自行排序。
5. **同一 client name + 同一 IP**：会话按 `addr` 建，重连会替换旧会话；多进程同 IP 会互顶。
6. **`Get` 是单次请求-响应**，不是长连接；不要用它做大文件流式传输。
7. **`Stats.RTT` 是桶近似且依赖本地时钟**，粗粒度下可能为 0；别拿它写 SLA 断言。
8. **`With*` 只对一端有意义时传另一端不报错**（被忽略），不要据此以为配置生效了。

## 诊断手段

```go
// 1) debug 日志（握手/重连/拒绝原因）—— 作为 New* 的 Option 传入
s, _ := udp.NewServers("0.0.0.0", 9000,
	udp.WithLogger(udp.NewDebugLogger(os.Stderr)),
	udp.WithLogLevel(udp.LogLevelDebug),
	udp.WithPacketTrace(true), // 脱敏数据报轨迹（cmd/name/msg_id/frag/counter/bytes）
)

// 2) 统计与事件
log.Printf("server stats: %+v", s.Stats())
log.Printf("client stats: %+v", c.Stats())
s.OnEvent(func(ev udp.Event) { log.Printf("event: %s", ev) })

// 3) 在线表（key = name@addr）
for k, v := range s.OnLineTable() {
	log.Printf("online: %s ip=%s last=%d", k, v.IP, v.LastTime)
}
```

排障顺序建议：**能否握手（AuthFailures/Connected）→ 能否单向送出（PacketsDropped/Backlog）→ 业务是否执行（handler 日志/Get 应答）→ 语义是否符合预期（见上节）**。
