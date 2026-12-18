---
description: "AI Agent 使用 beacon-tower 库的完整参考目录（API、场景模板、排障、测试、升级）"
---

# beacon-tower 技能参考文件索引

> 本目录服务于 `.agents/skills/beacon-tower/SKILL.md`。**按需读取，不要一次性全部加载**——
> SKILL.md 首轮只给最小可用信息（约束 + 心智模型 + 最小代码 + 自检清单），细节在下面 5 个文件里。

| 文件 | 什么时候读 | 内容 |
| --- | --- | --- |
| [`api.md`](./api.md) | 查签名、参数、默认值、错误、Stats/Event 字段 | 构造/生命周期、处理器注册、Put/Get/Notice、统计与事件、状态码与错误、Option 全表、语义速记 |
| [`patterns.md`](./patterns.md) | 写具体功能 | 周期上报+结果观察、下发/广播/回推、双向 Get、断网补发、大消息、嵌入宿主、安全上线、监控、业务编解码、Agent 形态 |
| [`troubleshooting.md`](./troubleshooting.md) | 代码能编译但行为不对 | 错误类型表、症状→原因表、7 条语义陷阱、诊断手段 |
| [`testing.md`](./testing.md) | 给接入方写测试 | 随机端口、测试 Option、轮询等待、握手/送达判定、弱网注意、不要断言什么 |
| [`upgrade.md`](./upgrade.md) | 处理旧代码或升级 | 版本源、SemVer 承诺、v0.0.x→v1.0.0 对照表、迁移步骤、兼容性清单 |

## 面向人类的文档（可直接转述）

| 文档 | 用途 |
| --- | --- |
| [`../../../../docs/usage-guide.md`](../../../../docs/usage-guide.md) | 完整上手教程（三分钟跑通、场景菜谱、配置速查、排障、上线清单、FAQ） |
| [`../../../../README.md`](../../../../README.md) | 协议设计、包头、握手、完整 API 全表、迁移指南 |
| [`../../../../docs/bench-baseline.md`](../../../../docs/bench-baseline.md) | 性能基线、覆盖率、缺陷修复验证数据 |

## 维护约定

- 本技能**只描述已发布的行为**（当前 v1.0.0）；源码改动后请同步 `api.md` 与 `upgrade.md`。
- 代码片段必须能编译：改动后要实际提取到临时 module（`require udp v0.0.0` + 本地 `replace`）跑 `go vet`。
- 不要在本目录写「内部实现细节」——`wire*`/`assembler`/`backlog` 等属于非 API 承诺面。
- 与人类文档的分工：这里追求**Agent 可用性**（短、可执行、有自检），人类文档追求**完整性与教学性**。
