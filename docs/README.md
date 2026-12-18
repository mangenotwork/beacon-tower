# beacon-tower 文档索引

按「你现在想干什么」来选文档。

| 你的目标 | 文档 | 预计阅读 |
| --- | --- | --- |
| 第一次用，想尽快跑起来 | [**使用指南**](./usage-guide.md) —— 3 分钟上手、场景菜谱、配置速查、排障手册、上线清单 | 20–30 分钟 |
| 查某个函数怎么用 | `go doc github.com/mangenotwork/beacon-tower/udp`，或 [README API 摘要](../README.md#api-摘要) | 按需 |
| 了解协议与安全设计（包头、握手、分片、重放防护） | [README](../README.md) | 30 分钟 |
| 看性能基线、覆盖率、缺陷修复验证 | [bench-baseline.md](./bench-baseline.md) | 10 分钟 |
| 想知道为什么不做 TCP / 不做传输抽象 | [design-transport.md](./design-transport.md) | 5 分钟 |
| 看需求清单、历史缺陷审计与迭代计划 | [PLAN.md](../PLAN.md) | 按需 |
| 直接跑现成代码 | [\_examples](../_examples)（basic / notice / security / embed / metrics） | 5 分钟 |
| **让 AI Agent 来写这个库的代码** | [Agent 技能说明](./agent-skill.md)（技能目录 `.agents/skills/beacon-tower/`，Agent 可自动发现并加载） | 3 分钟 |

## 推荐阅读路线

1. **接入前**：读 [使用指南](./usage-guide.md) 的 §1–§3（是什么 + 三分钟跑通 + 核心概念）。
2. **写业务时**：按场景查 §4 菜谱，配置查 §5，错误对照 §6。
3. **上线前**：过一遍 §8 检查清单。
4. **出问题时**：§7 排障手册 + 开 `WithLogLevel(Debug)` / `WithPacketTrace(true)`。
5. **想深入**：回 README 看协议设计，或看 `docs/bench-baseline.md` 的性能与验证数据。

## 文档维护约定

- 「使用指南」面向使用者，只讲**怎么用 + 为什么这样用**，不展开内部实现；
- 设计与协议细节写进 README；决策记录写进 `docs/design-*.md`；
- 性能/覆盖率等可复算数据写进 `docs/bench-baseline.md`；
- 需求、缺陷审计与迭代进度写进 `PLAN.md`。
- 版本号与发版流程以仓库根 [VERSION](../VERSION) 为唯一源，详见 README「版本策略」。
