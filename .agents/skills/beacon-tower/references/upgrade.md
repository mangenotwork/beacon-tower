# 版本与升级

## 当前版本

- 库版本 **v1.0.0**；`udp.Version()` 返回 `"v1.0.0"`。
- 仓库根 `VERSION` 是**唯一版本源**，`udp/version.go`、README 标注、CHANGELOG 首节由 `versiongate` 与 CI 校验一致。改版本请用 `go run ./versiongate -sync`（在库仓库内）。
- 安装：`go get github.com/mangenotwork/beacon-tower/udp@v1.0.0`。库本体是**独立 module**，子模块 tag 形如 `udp/v1.0.0`。

## 语义化版本承诺（v1 起）

| 变更 | 版本位 |
| --- | --- |
| 线格式变更 / 删除或改签名 / 语义破坏 | **MAJOR** |
| 新增 Option、新方法、`Stats` 加字段（向后兼容） | **MINOR** |
| 修复、文档 | **PATCH** |

**线格式版本独立**：包头内有协议版本字段（当前为 2），它与库版本不是一回事；协议不兼容通常意味着库 MAJOR 升级。

## v0.0.x → v1.0.0（破坏性，双端必须同时升级）

| 类别 | v0.0.x | v1.0.0 |
| --- | --- | --- |
| 线格式 | 15 B 明文头 + `sign` 字段 + DES-ECB | 30 B 头 + AES-256-GCM（包头作 AAD），每包 `counter` 防重放 |
| 配置 | `SetServersConf(name, code, secret)` / `SetClientConf(...)` | 函数式 `Option`（`WithName`/`WithConnectCode`/`WithSecret`/…） |
| 生命周期 | `Run()` 阻塞、接管 SIGTERM/SIGINT、`os.Exit` | `Start/Wait/Stop`（含 `*Context` 变体），**不接管信号** |
| 处理器 | `func(s *Servers, body []byte)`；Get 的 `int` 只在错误文本里 | `func(s *Servers, c *ClientInfo, body []byte) error`；状态码 `StatusCode`、业务码 `RemoteError` |
| 凭据 | 默认 `c` / 8 字节密钥，仅告警 | 默认凭据构造即 `ErrInsecureDefaults`；`secret` ≥16 B |
| Notice | `Notice` 返回 `(string, error)`；`SetNoticeRetry(max,timer int)` | `(NoticeResult, error)`；`*NoticeRetry` |
| 积压 | 包级全局、扫描当前目录 `*.udb` | 实例级、需 `WithBacklogDir`，只读写自己的 `<name>.udb` |
| 导出面 | 导出 `PacketEncoder/DesECB*/Sign*/GetDataMap`… | 内部实现不导出；只保留业务 API/类型 |
| 顺序语义 | 未承诺 | 明确「不保证顺序」，但业务不重复执行 |

迁移步骤：① 先升服务端再升全部客户端（或双端口并行灰度）；② `Set*Conf` → Option；③ 去掉对 `Run()` 信号/阻塞的依赖；④ 所有 `Put`/`Get`/注册返回的 `error` 都要处理；⑤ 需要补发的客户端配 `WithBacklogDir`；⑥ 凭据换成生产值（≥16B）；⑦ 外网场景评估 `WithRateLimit` + ACL + `WithServerName`。

## 兼容性判断清单

1. 双端 `udp.Version()` 主版本是否一致（0.x ↔ 1.x 不兼容）。
2. 双端 `maxDatagram` / `maxMessage` / `Compression` 是否一致。
3. 升级后若报 `ErrVersionMismatch` / `ErrAuthFailed`，先确认另一端也已升级。
4. 自定义改造：不要改线格式；业务字段放 `[]byte` 负载里。

## 升级 v1.0.0 → v1.x

按上表，`MINOR` 只会新增；升级后重新跑自己的集成测试，并检查：
- 新增字段是否影响你的 `Stats` 结构体序列化（`Stats` 是值类型，新增字段不破坏现有字段读取）。
- 新增 Option 是否有你需要的默认值变化（库承诺 MINOR 不改现有默认行为）。
