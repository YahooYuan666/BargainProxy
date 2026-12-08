# BargainProxy 网关 · PI-Desktop 供应商插件

把本机 **BargainProxy 网关**（`http://127.0.0.1:13140/v1`）加成 PI-Desktop 的模型供应商。

装完之后，PI-Desktop 的「设置 → 模型」里会多出一个 **BargainProxy 网关**，聊天时能直接选网关里的模型。

---

## 它做什么

- 在 manifest 里声明一条 provider 记录（`contributes.providers`），由 PI-Desktop 宿主自己落成真正的供应商行（PI-Desktop 的 ADR 0259 机制）。
- **模型列表留空**，让宿主自己去网关的 `GET /v1/models` 拉。
  网关加了模型，PI-Desktop 刷新一下就有，**不用重装这个插件**。

## 它不做什么

- 不起后台服务、不开端口、不写文件。
- 不接触密钥。网关如果设了 `api_key`，在「设置 → 模型」里填，PI-Desktop 存进它自己的密钥库。
- 不代理请求。请求由 PI-Desktop 直接发往本机 `127.0.0.1:13140`。

---

## 为什么用 Chat Completions

网关四种协议都能收（Chat Completions / Responses / Anthropic Messages / Gemini v1beta）。这里选 **Chat Completions**，理由：

1. 它是 PI-Desktop 的默认线路（`apiStyle` 不写时的默认值），行为最可预期。
2. 网关对这条线路的实现最完整，不需要任何协议转换。
3. `vendorKey` 填 `custom`，避免触发 models.dev 目录合并和 npm 适配器推导。

> 想用 Anthropic 线路？把 manifest 里的 `apiStyle` 改成 `anthropic_messages`，`baseUrl` 保持 `http://127.0.0.1:13140`（**不带 `/v1`**，宿主会自己拼 `/messages`）。可以再加一条 provider 记录并存，不会冲突。

---

## 安装

**PI-Desktop 插件有两种形态，别混：**

| 形态 | 是什么 | 怎么装 |
| --- | --- | --- |
| **源码目录** | 就是这个文件夹 | 插件页 → **Load dev plugin** → 选目录。改完立刻生效，适合调试 |
| **`.piplug` 压缩包** | 打包后的单文件 | 插件页 → **Install plugin package** → 选 `.piplug` |

`.piplug` **不是普通 zip**：必须是 **store-only（不压缩）** zip，每个条目 `method=0`。
用 `zip` / `tar` / 7-Zip 打的包装不上，安装器会拒绝 deflated 条目。

### 方式一：开发模式

插件页 → **Load dev plugin** → 选 `local.bargainproxy` 目录。

### 方式二：装打包文件

已打好：`dist/local.bargainproxy-0.1.0.piplug`（7545 字节，sha256 `494eb446...`）

插件页 → **Install plugin package** → 选它。

重新打包（改完源码后）：

```bash
python ../pack_plugin.py local.bargainproxy
```

> 目录名必须等于 manifest 里的 `id`（这里是 `local.bargainproxy`），安装器会校验。

---

## 前置条件

1. **网关在跑**：`curl http://127.0.0.1:13140/v1/models` 能返回 JSON。
2. **PI-Desktop ≥ 0.21.0**（`provider.register` 权限和 `contributes.providers` 是这个版本线的能力）。

---

## 装好之后怎么用

1. 打开「设置 → 模型 → AI 供应商」，找到 **BargainProxy 网关**。
2. 如果网关设了 `api_key`，填进去；没设就随便填一个占位（宿主要求有 Key 才会启用这一行）。
3. 点刷新，宿主办 `GET /v1/models` 把网关的模型拉进来。
4. 回到对话，模型选择器里选网关的模型就能聊了。

---

## 排错

| 现象 | 原因 | 处理 |
|---|---|---|
| 插件页显示但模型列表空 | 网关没跑，或 Key 没填 | 先 `curl 127.0.0.1:13140/v1/models` 确认；再补 Key |
| 请求报连接失败 | 网关端口不是 13140 | 改 manifest 的 `baseUrl` 后重新加载插件 |
| 模型名不对 / 少 | 网关自己没挂那个模型 | 网关侧加模型，PI-Desktop 刷新即可 |

---

## 文件

```
bargainproxy-pi-desktop/
├── manifest.json   供应商声明（唯一实质内容）
├── main.js         空壳，只为满足入口要求
└── README.md       本文件
```

---

MIT License · YahooYuan666
