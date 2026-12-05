# OpenCode 插件：BargainProxy 网关模型自动发现

把本机 BargainProxy 网关（`http://127.0.0.1:13140/v1`）接入 **OpenCode 桌面版 v2.4.2**，
模型列表由插件在启动时从网关 `/v1/models` 实时拉取，**不写死任何模型名**。

网关里加一个渠道或模型，OpenCode 重启后自己就出现了，客户端不需要改配置。

## 为什么需要插件

OpenCode 只对少数硬编码的本机运行时（Ollama、LM Studio、vLLM）自动轮询模型，
自定义 OpenAI 兼容端点被当成**静态供应商**——模型必须逐个手写。
这是官方行为，不是缺陷，插件是官方提供的绕过方式。

## 安装

```bash
cp bargainproxy.ts ~/.config/opencode/plugins/
```

然后重启 OpenCode。插件目录是 `~/.config/opencode/plugins/`，
**放这里对所有项目生效**（不是项目目录下的 `plugins/`）。

配置文件 `~/.config/opencode/opencode.jsonc` 需要同时声明供应商行和推理档位，
见本目录 `opencode.jsonc.example`。

## 插件与配置的分工（两者不能互相替代）

实测确认（OpenCode 2.4.2），各管一半：

| | 谁提供 | 为什么 |
|---|---|---|
| 模型清单 | **插件**（启动时拉 `/v1/models`） | 配置只能写死；插件让它跟着网关走 |
| 上下文/输出上限、识图、工具能力 | **插件** | 从网关返回的元数据直接映射 |
| 推理档位（`#low` / `#high` / `#max`） | **配置** | 见下 |

## 你在界面里关掉的模型会不会被插件弄回来

**不会。** 这点容易搞混，实测结论如下（OpenCode 2.4.2，2026-11-27）：

| 开关在哪 | 谁管 | 插件能否影响 |
|---|---|---|
| 桌面版界面上的模型开关 | 桌面版自己，存在 `%APPDATA%\ai.opencode.desktop\drafts.sqlite`（`state` 表 → `opencode.global.dat` → `model` → `user[]`，`visibility: "hide"`） | **完全碰不到**。`visibility` 这个词在服务端包里 0 命中，是纯前端过滤。重启、插件重写都改不了它 |
| `opencode.jsonc` 里的 `disabled: true` | 服务端 | **碰不到**。该过滤发生在插件 transform 之后，插件写入也复活不了 |

所以两种关闭方式都不会被自动发现覆盖。

**插件真正会破坏的是「你手写的模型条目」**——以前每次启动都 `models.set()` 整份覆盖，
你自己加进配置的私有模型、自建端点、单独设的 limit 会被丢掉。现在改成**只补不改**：
已存在的一律不动，只追加网关里新出现的 id。

> 顺带说明：插件不删除网关已下架的模型。没有删除 API，偷偷删用户看得到的列表更糟。
> 请求一个失效模型会由网关返回明确的「无路由」错误，不会静默。

推理档位必须在配置文件里声明，原因是 OpenCode 的字段分层：

- `Config.Model.Capabilities.reasoning`（配置文件 schema）才有 `effort` / `toggle` 字段，
  源码注释原文：*"OpenCode builds the model's variants from it"*。
- 运行时 `Model.Info.capabilities`（插件能写的那个对象）**没有 `reasoning` 字段**，
  只有 `tools` / `freeform` / `input` / `output` / `temperature`。

所以插件在物理上无法提供推理档位。实测佐证：

```
bargainproxy/glm-5.3#high   -> 正常推理
bargainproxy/glm-5.3#nope   -> Error: Variant unavailable
```

证明 `effort: ["low","high","max"]` 确实生成了真实可选的变体，而不是被静默忽略。

两者不冲突：插件 `transform` 阶段读不到配置里声明的模型（配置尚未合入），
所以插件只覆盖模型清单（`editor.models.set`），配置里的 `reasoning` 声明完整保留。

## 密钥

`apiKey` 填的是占位字符串 `opencode`。

本机网关 `config.json` 里 `api_key` 为空，**不校验任何密钥**。
但 OpenCode 规定这个字段不能为空，否则直接报 `Missing auth credential: apiKey`、请求不发。
所以这里只是满足客户端校验，不是密码。

**将来网关设了真 `api_key`**，才需要把 `opencode.jsonc` 里的
`settings.apiKey` 和插件里的 `PLACEHOLDER_KEY` 换成那个真值，否则会 401。

## 已知缺口：7 个模型没有上限数据

网关 `/v1/models` 对以下模型**不返回** `limit` / `modalities` / `tool_call`：
`gemini-4-hydrogen`、`gemini-claude-opus-4-6-thinking`、`gemini-claude-sonnet-4-6`、
`hy4`、`hy4-flash`、`qwen4-max`、`gemini-3.1-flash-image`。

原因是网关的 `internal/config/modelspec.go` 里没有这 7 个的 spec 行，而
`internal/server/models_shape.go` 的既定规则是 **never invent**：没有 spec 行就一个能力键都不写，
不用补丁数字掩盖未知。

插件对缺失字段的处理是保留 `Model.Info.default()` 的值（context 200000 / output 32000），
**不自己编数字**。影响：这 7 个模型在 OpenCode 里显示的上下文窗口偏小，
实际请求不受限（网关不按客户端声明裁剪）。

要修就修网关侧 `modelspec.go` 补 spec 行，那是单一事实源，面板和 `/v1/models` 一起受益。

## 版本锁定

针对 **OpenCode 2.4.2** 实测。核心 API 来自 `@opencode/plugin@2.4.2`：

```ts
Plugin.define({ id, setup(ctx) })
ctx.provider.transform((editor) => {
  editor.add({ info, models })          // 新增供应商
  editor.models.set(providerID, models) // 覆盖模型清单
})
Provider.Info.empty(id) / Model.Info.default(providerID, modelID)
```

OpenCode v1 用的是 `provider` + `npm` + `server()`，**在这台机器上完全不生效**，
不要照抄 v1 的文档。
