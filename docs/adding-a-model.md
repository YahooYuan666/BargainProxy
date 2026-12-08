# 加模型 / 挂新模型 id 时的登记清单

**加「渠道」和加「模型」是两件不同的事。** 现有渠道清单（`internal/config/config.go`、路由表等 11 处）只管前者；一个模型被路由之后，还要在下面三张表里登记，否则网关会出现**看起来像模型没能力**的故障。

## 为什么单独有这份清单

2026-11-27（BP-359）发现 7 个已经路由、能用、能思考的模型，在 `/v1/models` 里一个能力字段都没有。根因不是驱动坏了，是这三张表漏登记：

| 表 | 文件 | 漏了会怎样 |
|---|---|---|
| 能力声明 | `internal/config/modelspec.go` | `/v1/models` 按 never-invent 规则**一个能力键都不输出** → 客户端把模型当纯文本、无思考档位。**症状最误导**：看起来像模型不会思考 |
| 上下文 | `internal/config/context.go` | `context_length` 缺 → 客户端退回自己的默认窗口（OpenCode 默认 200k） |
| 输出上限 | `internal/config/outputlimit.go` | `max_tokens` 不被钳制，且 `limit.output` 缺 |

历史实例：BP-326 加 `gemini-4-hydrogen` 改了驱动和面板 9 处，`modelspec.go` 一行没碰；BP-336 加 `hy4` 只加了 `context.go`，于是出现 `context_length=300000` 有值而 `limit.context` 空着的自相矛盾。

## 加一个模型要做的

1. **`modelspec.go`**：用 **canonical id**（`/v1/models` 公布的名字）加行。路由绑的原生名不是 canonical 时，用 `modelAliases` 归过去，别名本身不写数值。
2. **`context.go`**：加同一个 id（`/v1/models` 公布的名字，以及驱动实际发送的原生名，两者都要）。
3. **`outputlimit.go`**：加同一个 id。
4. `go test ./internal/config/ -run BP359` 必须绿。

## 三条硬规则

- **没有记录来源的数字，一个都不要填。** 这是本项目的核心规则（`models_shape.go` 的 never-invent）。缺字段是诚实的，编一个数字会让客户端按错窗口算自动压缩。
  - 反例（我犯过的错）：补 Claude 行时凭印象写了 `ContextLen: 200000`，仓库里查不到任何来源，被 `TestModelsRichMetadata` 抓出来。
- **三张表的数值必须相等。** 曾经 `kimi-k2.6/k2.7` 一张表 262144、另一张 256000；`minimax-m3` 1048576 vs 512000。客户端看到的是一个数，钳制执行的是另一个。
- **数值以「实测」优先于「厂商宣传」。** `context.go` 里标了「实测 CN」的优先于 models.dev 的 headline 数字。

## 自动校验

`internal/config/bp359_tables_agree_test.go` 有三条通用断言，不需要人记：

- `TestBP359TablesAgreeOnSharedModels` — 同一 id 在两表都有值时，数值必须相等
- `TestBP359EveryKnownModelIsDeclared` — context/output 有值就必须能解析到 spec 行（含别名）
- `TestBP359EveryDeclaredFigureIsEnforceable` — spec 声明了数值，旧表就必须有对应行（否则 `ClampOutput` 管不到）

加模型漏登记时，这三条会红，不需要靠 checklist 自觉。
