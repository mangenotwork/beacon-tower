# 给 AI Agent 用的技能（Skill）

除了给人看的文档，本仓库还提供一个 **Agent 可直接加载的技能目录**，让 AI 在写/审/查本库代码时按需拿到正确约束与模板，而不是每次都通读 README。

## 位置与格式

```
.agents/skills/beacon-tower/          # 仓库级技能根（放在仓库根，随仓库一起版本化）
├── SKILL.md                          # 技能入口：frontmatter(name/description) + 最小上下文
└── references/                       # 按需加载的细节文档
    ├── README.md                     # 参考目录索引与维护约定
    ├── api.md                        # 方法签名/参数/默认值/错误/Stats/Event
    ├── patterns.md                   # 场景代码模板（上报/下发/问答/补发/大包/嵌入/安全/监控）
    ├── troubleshooting.md            # 错误类型表 + 症状→原因 + 语义陷阱 + 诊断手段
    ├── testing.md                    # 给接入方写测试的套路与反 flaky 清单
    └── upgrade.md                    # 版本源、SemVer 承诺、v0.0.x→v1.0.0 迁移
```

`SKILL.md` 的 frontmatter 只有 `name` + `description`（外加轻量 `whenToUse`/`metadata`）。**发现机制**：DSH 的本地技能提供者会扫描仓库根的 `.agents/skills/`；该技能在会话中会以 `beacon-tower` 出现在技能目录里，Agent 用技能加载工具加载后，再按 SKILL.md 的表格**按需读取** `references/*.md`。

## 设计原则（为什么这样分）

| 原则 | 做法 |
| --- | --- |
| 首轮最小上下文 | `SKILL.md` 只放：8 条硬约束、三选一交互表、最小可运行代码、按任务查哪份参考、交付前自检、禁止事项 |
| 细节延迟加载 | 5 份参考文件按任务拆分；Agent 只在需要时读 1–2 份，避免一次性灌满上下文 |
| 可执行性优先 | 代码片段都**实际编译过**（见下方“质量保证”），不是示意 |
| 约束前置 | 最容易写错的地方（默认凭据被拒、Put handler 必须返回 error、Get handler 注册在错的一方、至少一次语义）放在 SKILL.md 开头 |
| 与人类文档分工 | 技能追求“短、可执行、带自检”；`docs/usage-guide.md` 追求“完整、教学”；`README.md` 追求“参考手册” |

## 质量保证

1. **frontmatter 可解析**：`name` / `description`（`description` 写明“何时使用”，便于自动触发）。
2. **引用完整**：SKILL.md 表格里的 5 个 `references/*.md` 与索引中的链接逐条校验存在。
3. **代码块可编译**：SKILL.md、`patterns.md`、`troubleshooting.md` 与 `testing.md` 的 Go 代码块全部提取到临时 module（`require github.com/mangenotwork/beacon-tower/udp v0.0.0` + 本地 `replace`）后 `go vet` 通过；为此修正了 5 处片段（未使用的 `err`/`s`、重复 `:=`、`NoticeHandleFunc` 传了错误类型的函数、缺 `Start` 示例）。
4. **不泄漏内部实现**：技能不教 Agent 改库源码或依赖 `wire*`/`assembler`/`backlog` 等非承诺面。

## 如何安装到其它工作区

技能是“目录 + SKILL.md”，无需构建：

- **随仓库使用（推荐）**：把 `.agents/skills/` 提交在仓库里，任何在此仓库打开的 Agent 会话都能发现它。
- **安装到用户级**：把整个 `beacon-tower/` 目录复制到用户技能根（例如 `~/.dsh/skills/beacon-tower/`），对所有工作区可用。注意**不要同时在仓库级和用户级放同名技能**，否则会出现重名解析告警。
- **给别的仓库用**：把目录复制到目标仓库根的 `.agents/skills/`，并确认 `references/` 里的仓库内相对链接（指向 `docs/`、`README.md`）在该仓库存在，或改写为绝对/上游链接。

## 验证是否被 Agent 发现

在会话里查看可用技能列表应出现 `beacon-tower`；或让 Agent 执行「加载 beacon-tower 技能并按其自检清单检查这段代码」。若未出现，检查：目录名必须是 `beacon-tower`、入口文件名必须是 `SKILL.md`、frontmatter 必须是 YAML 且以 `---` 包裹、仓库根必须是 Git 工作树根（仓库级技能按 Git 根定位）。
