<p align="center">
  <img src="assets/logo.svg" alt="TurnShield" width="460">
</p>

# TurnShield

**一个无损、多租户的 OpenAI 兼容网关保护层：在不摘要、不截断、不丢弃任何上下文的前提下，让每个请求都低于服务商的「单请求模型轮次上限」。**

TurnShield 位于客户端与任意 OpenAI 兼容服务商之间（Responses API 或 Chat Completions）。它按服务商完全相同的规则计数；当请求接近上限时，把较早的轮次改写为**逐字转录文本**；保留提示缓存；服务商仍然拒绝时自动重试一次；并按租户统计 token 与缓存命中。

它是**独立 HTTP 服务**（单一静态二进制、零运行时依赖），不是某个宿主程序的插件。任何能修改 base URL 的客户端都能使用：Codex、OpenCode、Hermes、pi/omp、Cline、Kilo、Cursor、自研 agent、脚本、`curl`。

---

## 目录

1. [它解决什么问题](#1-它解决什么问题)
2. [TurnShield 是什么、不是什么](#2-turnshield-是什么不是什么)
3. [工作原理](#3-工作原理)
4. [无损折叠](#4-无损折叠)
5. [提示缓存处理](#5-提示缓存处理)
6. [功能总览](#6-功能总览)
7. [快速开始](#7-快速开始)
8. [配置说明](#8-配置说明)
9. [端点、响应头、指标](#9-端点响应头指标)
10. [管理 API 与仪表盘](#10-管理-api-与仪表盘)
11. [部署](#11-部署)
12. [运维手册](#12-运维手册)
13. [性能](#13-性能)
14. [服务商身份与使用条款](#14-服务商身份与使用条款)
15. [安全模型](#15-安全模型)
16. [故障排查](#16-故障排查)
17. [限制](#17-限制)
18. [与插件式方案的对比](#18-与插件式方案的对比)
19. [开发](#19-开发)
20. [客户端兼容性](#20-客户端兼容性)
21. [许可证](#21-许可证)

---

## 1. 它解决什么问题

部分网关 / 中转站（例如星驰类中转）会实施**单请求模型轮次上限**。它们在每个请求体内统计：

- 每个 assistant 消息块，加上
- 每个函数 / 工具调用项。

当计数超过上限，请求被拒绝，返回 HTTP 400，例如：

```
{"error":{"code":"session_turn_limit_exceeded","message":"…reached 100 model turns…"}}
```

这是**按请求、无状态**的限制。轮换 session id 或 cache key 都没有用。因此长时间 agent 会话会在任务中途失败，尽管模型的上下文窗口远未填满——1M token 的窗口照样会在 100 轮处失败，因为计数的是轮次，不是 token。

客户端压缩（对会话做摘要）能让报错消失，但代价是丢掉信息：文件内容、命令输出、早期指令。任务最复杂的时候，模型质量反而下降。

TurnShield 用**零信息损失**的方式解决轮次上限。

---

## 2. TurnShield 是什么、不是什么

**它是：**

- 具备轮次预算感知的 OpenAI 兼容反向代理；
- 多租户服务（每租户独立 key、策略、配额、指标）；
- 对提示缓存友好的请求改写层；
- 可观测：Prometheus 指标、结构化 JSON 日志、管理 API 与仪表盘。

**它不是：**

- 不是模型、路由器或负载均衡器；
- 不是摘要器——永远不调用模型来「腾空间」；
- 不是宿主插件——它运行在客户端之外；
- 不缓存模型答案——LLM 输出不是幂等的，绝不回放。

---

## 3. 工作原理

```
┌──────────┐   Bearer shk_<租户>     ┌────────────────────────────┐   Bearer <服务商 key>    ┌──────────────┐
│  客户端  │ ──────────────────────► │        TurnShield          │ ────────────────────────► │   服务商     │
│ Codex    │                         │  1 认证租户                 │                           │   /v1/*      │
│ Hermes   │ ◄────────────────────── │  2 协议规范化               │ ◄──────────────────────── │  (Responses │
│ OpenCode │   SSE 原样转发           │  3 统计轮次                 │   JSON 或 SSE             │   或 Chat)   │
└──────────┘                         │  4 无损改写                 │                           └──────────────┘
                                     │  5 转发 + 重试一次           │
                                     │  6 记录用量与缓存            │
                                     └────────────────────────────┘
```

### 请求生命周期

1. **认证。** 客户端 bearer token 解析为租户；缺失或未知 ⇒ `401`。每租户限速（`rpm`）与并发上限（`max_in_flight`）⇒ `429`。
2. **读取请求体**，硬上限 64 MiB。非 JSON、`GET`、以及 TurnShield 不认识的请求体**逐字节原样转发**，未知流量绝不会被破坏。
3. **规范化**（仅 Responses API）：强制 `store:false`、删除 `previous_response_id`、把 `system`/`developer` 项提升为 `instructions`。部分网关会丢弃这两种角色的 `input` 项，提升后仍然生效。
4. **计数**：与服务商完全一致——assistant 块 + 函数调用。
5. **改写较早轮次**：当计数达到 `hard` 时（见 §4）。
6. **转发**：使用租户的服务商 key 与 User-Agent；流式响应逐块 flush 给客户端，不缓冲。
7. **重试一次**：服务商返回轮次上限错误时（更深改写）；或 `429/5xx` 瞬时错误时（短暂退避）。
8. **记录**用量与缓存数字（JSON 或 SSE），并输出为指标、日志与管理统计。

### 轮次计数规则

| 协议 | 计入 | 不计入 |
|---|---|---|
| Responses | `role:"assistant"` 消息项、`function_call` 项 | `function_call_output`、用户消息、图片、reasoning 项 |
| Chat Completions | `role:"assistant"` 消息（各 1）+ `tool_calls` 的每一项 | `role:"tool"` 结果、user/system 消息 |

这与网关的计数方式一致，因此 TurnShield 的数字就是决定请求是否被接受的那个数字。

---

## 4. 无损折叠

当请求会携带 `hard` 个轮次时，TurnShield 把**较早**的轮次改写为逐字转录文本，以普通用户文本承载：

```
[turn-shield] Verbatim transcript of earlier turns. Nothing was summarised or truncated:
every assistant message, tool call and tool result below is the original content.

<<<turn 1>>>
user: fix the failing build
assistant: checking the package first
call bash({"cmd":"go build ./..."})
result [call_1]: <完整的原始输出，每一个字节>

<<<turn 2>>>
…
```

保证：

| 特性 | 说明 |
|---|---|
| **不摘要** | 内容是原文，不是模型生成的概括 |
| **不截断** | 100 KB 的工具输出仍是 100 KB；只在**条目之间**切分，绝不在条目内部切断 |
| **不重复** | 之前的转录被逐字复用，多次折叠既不嵌套也不重复 |
| **工具结果保留** | 调用参数与输出按顺序渲染 |
| **图片保留** | `input_image` / `image_url` 作为真实内容片段保留 |
| **用户指令保留** | 每条用户消息按顺序出现 |
| **最新窗口保持结构化** | 最后 `keep_turns` 个计入轮次保留真实工具调用结构 |
| **零模型调用** | 纯 JSON 改写：无额外费用、无额外延迟 |

唯一改变的是旧轮次的**形态**：它们以文本而非类型化工具块到达。内容完整；转录带有明确标记，模型会把它当作历史而非新指令。

真实服务商上的实测：

- 一个 90 轮请求，其最早的工具输出含唯一标记，转发时请求体 **194,755 字节**、标记完好，`folded=75`、`turns=30`、`X-TurnShield-Lossless: 1`；
- 单条 100 KB 工具输出在折叠后逐字节完整（单元测试）；
- 连续三次折叠后，每个标记**恰好出现一次**（单元测试）。

---

## 5. 提示缓存处理

如果前缀被改写，折叠会破坏缓存。TurnShield 规避了这一点：

| 行为 | 效果 |
|---|---|
| 折叠边界按用户轮次划分 | 边界之前的前缀逐字节不变 |
| 之前的转录逐字复用 | 新的折叠是**延长**前缀，而不是重构 |
| `prompt_cache_key` 原样透传（`cache_key: preserve`） | 服务商保持同一缓存命名空间 |
| `cache_key: derive` | 客户端未提供时生成稳定 key `tsh_…`（租户 + 模型 + 首条用户消息） |
| 保留窗口保持结构化 | 只有边界移动，尾部形态不变 |
| `store:false`、无 `previous_response_id` | 没有会使缓存失效的服务端状态 |

缓存数据**取自服务商**，同时支持 JSON 与 SSE，并兼容不发送 prompt 计数的服务商（用 `total_tokens - output_tokens` 推导）：

- `turnshield_prompt_tokens_total`、`turnshield_cache_read_tokens_total`、`turnshield_completion_tokens_total`；
- 日志行 `{"msg":"usage","prompt_tokens":7489,"cached_tokens":3968,"cache_hit":0.5299,…}`；
- `/admin/stats` 与仪表盘中的每租户命中率。

对真实网关重复发送 7.5k token 提示时观测到：`prompt=7489 cached=3968` → **53%** 命中；多次请求后每租户聚合命中率 **49.6%**。短提示为 0——服务商只在达到一定规模后缓存，而 TurnShield 从不编造数字。

---

## 6. 功能总览

| 领域 | 能力 |
|---|---|
| 轮次预算 | 每租户 `cap` / `hard` / `target` / `keep_turns`，与网关一致的精确计数 |
| 无损 | 逐字改写、按条目边界切分、图片保留、不重复 |
| 缓存 | 前缀保留、key 保留/派生、从服务商 usage 实测命中率 |
| 重试 | 轮次上限 ⇒ 更深改写 + 重试一次；`429/5xx` ⇒ 瞬时重试一次 |
| 协议 | Responses API、Chat Completions、SSE 无缓冲流式 |
| 透明性 | 全部 `/v1/*` 转发（models、embeddings、未来端点）；未知请求体不动 |
| 多租户 | 每租户 key、服务商 key、UA、RPM、并发上限、额外请求头、策略 |
| 可观测 | Prometheus 指标、每请求 JSON 日志、请求 id、管理 JSON + 仪表盘 |
| 运维 | `SIGHUP` 热重载、优雅退出、panic 恢复、配置校验（`-check`） |
| 交付物 | 单一二进制、`Makefile`、Dockerfile、加固的 systemd 单元 |

---

## 7. 快速开始

### 构建

```bash
git clone <your-fork> turnshield && cd turnshield
make build            # 或：go build -trimpath -ldflags "-s -w" -o turnshield ./cmd/turnshield
./turnshield -version
```

### 最小配置

```bash
cat > config.json <<'JSON'
{
  "listen": ":8788",
  "upstream": "https://api.xingchiapi.com/v1",
  "admin_token": "${TS_ADMIN_TOKEN}",
  "defaults": {"cap": 100, "hard": 80, "target": 45, "keep_turns": 30,
               "retry_on_limit": true, "cache_key": "preserve"},
  "tenants": [
    {
      "name": "hermes",
      "keys": ["${TS_KEY_HERMES}"],
      "upstream_key": "${XINGCHI_API_KEY}",
      "user_agent": "opencode/2.4.4",
      "rpm": 240,
      "max_in_flight": 8
    }
  ]
}
JSON
```

配置中的每个 `${VAR}` 在加载时从环境变量展开，因此文件里不需要存放任何密钥。

### 运行

```bash
export XINGCHI_API_KEY=sk-...                      # 服务商 key
export TS_KEY_HERMES=shk_$(openssl rand -hex 16)   # 客户端将使用的 key
export TS_ADMIN_TOKEN=$(openssl rand -hex 24)

./turnshield -config config.json -check       # 仅校验
./turnshield -config config.json              # 运行
```

### 让客户端接入

```bash
export OPENAI_BASE_URL=http://127.0.0.1:8788/v1
export OPENAI_API_KEY=$TS_KEY_HERMES
```

用 `curl` 做一次流式冒烟测试（与真实 agent 一致）：

```bash
curl -sN http://127.0.0.1:8788/v1/responses \
  -H "Authorization: Bearer $TS_KEY_HERMES" \
  -H "Content-Type: application/json" \
  -H "Accept: text/event-stream" \
  -d '{"model":"gpt-6.3-astra","stream":true,
       "input":[{"type":"message","role":"user",
                 "content":[{"type":"input_text","text":"say hi"}]}]}'
```

健康检查：

```bash
curl -s localhost:8788/healthz
curl -s localhost:8788/metrics | head
```

---

## 8. 配置说明

### 顶层字段

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `listen` | string | `:8788` | 监听地址 |
| `upstream` | string | —（必填） | 服务商基础地址，例如 `https://api.xingchiapi.com/v1` |
| `upstream_timeout` | duration | `10m` | 单次交换总超时 |
| `admin_token` | string | 空 | 启用 `/admin/*`；为空则关闭管理 API |
| `probe_cache_seconds` | int | `30` | 缓存幂等 GET 探测（`models`、`props`），避免 agent 每轮都多一次上游往返；`0` 关闭 |
| `first_byte_timeout_seconds` | int | `45` | 等待上游响应头的最长秒数，超时即中止并重试一次；把挂起的上游调用变成快速失败，而不是数分钟等待 |
| `stream_idle_timeout_seconds` | int | `0`（关闭） | 流式回答在该秒数内没有任何字节时中止；建议设为 `90`，避免上游卡住的流式响应长时间占用客户端 |
| `defaults` | object | — | 租户继承的策略 |
| `tenants[]` | array | —（必填） | 至少一个租户 |

未知字段会在加载时被拒绝，拼写错误立即失败，而不是悄悄回退到默认值。

### 策略（`defaults` 或每租户）

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `cap` | int | `100` | 服务商的单请求轮次硬上限 |
| `hard` | int | `cap-20` | 请求将携带这么多轮次时执行改写 |
| `target` | int | `cap` 的 45% | 改写后保留的轮次数 |
| `keep_turns` | int | `30` | 保持完整结构的最新轮次数 |
| `retry_on_limit` | bool | `true` | 服务商拒绝时用更深改写重试一次 |
| `max_input_tokens` | int | `0` | 可选的上下文预算；`0` 关闭 |
| `cache_key` | string | `preserve` | `preserve` 或 `derive` |

### 租户字段

| 字段 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `name` | string | —（必填） | 指标、日志、管理界面中的标签 |
| `keys[]` | array | —（必填） | 客户端 bearer token；支持 `${ENV}` |
| `upstream_key` | string | —（必填） | 真实服务商 key；支持 `${ENV}` |
| `user_agent` | string | 空 | 为空时转发客户端自己的 User-Agent；只有在需要匹配服务商白名单时，才填你**实际运行**的客户端身份 |
| `rpm` | int | `0` | 每分钟请求数，`0` = 不限 |
| `max_in_flight` | int | `0` | 每租户并发上限，`0` = 不限 |
| `extra_headers` | object | `{}` | 额外上游请求头（例如 `Originator`） |
| `upstream_keys[]` | array | — | 凭证池；失败的 key 会被停用（见第 20 节） |
| `model` | string | 空 | 为来自该租户的每个请求固定模型 |
| `models[]` | array | 空 | 当服务商以未知模型拒绝时的有序回退模型列表 |
| `model_park_seconds` | int | `300` | 被拒绝的模型在再次尝试前被跳过的时长 |
| `stream_upstream` | bool | `false` | 以流式请求上游并重组，服务非流式客户端 |
| `session_affinity` | bool | `true` | 将对话固定到为其服务的凭证（每个会话一个提示缓存） |
| `loop_guard_requests` | int | `0` | 窗口内重复超过该次数的相同载荷将被本地拒绝；`0` 关闭 |
| `loop_guard_window_seconds` | int | `10` | `loop_guard_requests` 的统计窗口 |
| 策略字段 | — | 继承 | `cap`、`hard`、`target`、`keep_turns`、`retry_on_limit`、`max_input_tokens`、`cache_key` |

### 调参建议

| 现象 | 调整 |
|---|---|
| 服务商偶尔仍在上限处拒绝 | 降低 `hard`（如 70），保持 `retry_on_limit: true` |
| 请求仍大但未到上限 | 适度提高 `hard`/`target`；关注 token 而非轮次 |
| 工具密集的长轮次折叠耗时 | 提高 `keep_turns` 保留结构，降低 `target` 换取余量 |
| 以大型文件为主的工作负载 | 设置 `max_input_tokens`（例如 `260000`） |

---

## 9. 端点、响应头、指标

### 端点

| 方法与路径 | 用途 |
|---|---|
| `ANY /v1/*` | 转发到上游（responses、chat/completions、models、embeddings 等） |
| `GET /healthz`、`/readyz` | 存活检查：状态、运行时长、租户数、在飞请求 |
| `GET /metrics` | Prometheus 文本；仅本机回环可访问，来自网络地址需携带管理 token |
| `GET /admin/stats` | 每租户 JSON 计数（需管理 token） |
| `GET /admin/tenants` | 每租户生效策略（需管理 token） |
| `GET /admin/ui` | 零依赖仪表盘；在页面中粘贴管理 token（保存在 URL fragment，仅通过 `Authorization` 头发送） |

### TurnShield 添加的响应头

| 响应头 | 含义 |
|---|---|
| `X-TurnShield-Version` | 服务版本 |
| `X-TurnShield-Turns` | 改写后计入的轮次（服务商看到的数字） |
| `X-TurnShield-Turns-Before` | 改写前计入的轮次 |
| `X-TurnShield-Folded` | 移入转录的轮次数 |
| `X-TurnShield-Kept-Turns` | 改写后保留完整结构的最近轮次数 |
| `X-TurnShield-Transcript-Chars` | 移入逐字转录的字符数 |
| `X-TurnShield-Model` | 实际发往上游的模型（固定或回退后） |
| `X-TurnShield-Lossless` | 发生无损改写时为 `1` |
| `X-TurnShield-Retry` | 走了重试路径时为 `1` |
| `X-Request-Id` | 请求 id，日志中同样存在 |

### 指标

| 指标 | 类型 | 标签 |
|---|---|---|
| `turnshield_requests_total` | counter | `tenant`、`protocol`、`status` |
| `turnshield_folds_total` | counter | `tenant` |
| `turnshield_folded_turns_total` | counter | `tenant` |
| `turnshield_transcript_chars_total` | counter | `tenant` |
| `turnshield_retries_total` | counter | `tenant` |
| `turnshield_transient_retries_total` | counter | `tenant`、`reason` |
| `turnshield_model_failover_total` | counter | `tenant` |
| `turnshield_upstream_errors_total` | counter | `tenant`、`class` |
| `turnshield_loop_guard_total` | counter | `tenant` |
| `turnshield_prompt_tokens_total` | counter | `tenant` |
| `turnshield_cache_read_tokens_total` | counter | `tenant` |
| `turnshield_completion_tokens_total` | counter | `tenant` |
| `turnshield_upstream_seconds` | histogram | — |
| `turnshield_uptime_seconds` | gauge | — |

`/admin/stats` 中每租户的 `errors` 只统计需要处理的故障：`5xx`、`401`、`403`、`429`。
上游 `404` 属于正常探测流量（客户端会试探 `/v1/props`、`/v1/models/<未知>`），它们仍可在
`turnshield_requests_total` 中看到，但不会污染错误计数。

### 日志

每个请求一行 JSON，每次用量报告一行：

```json
{"level":"INFO","msg":"request","rid":"9f2c…","tenant":"hermes","path":"/v1/responses",
 "protocol":"responses","status":200,"turns_before":91,"turns_after":44,
 "folded_turns":47,"retried":false,"transcript_chars":18234,"lossless":true,
 "duration_ms":8123}
{"level":"INFO","msg":"usage","rid":"9f2c…","tenant":"hermes","prompt_tokens":7489,
 "cached_tokens":3968,"cache_hit":0.5299,"output_tokens":57,
 "turns_before":91,"turns_after":44}
```

密钥永不写日志。

---

## 10. 管理 API 与仪表盘

```bash
curl -H "Authorization: Bearer $TS_ADMIN_TOKEN" localhost:8788/admin/stats | jq
```

```json
{
  "version": "1.0.0",
  "uptime_s": 189,
  "upstream": "https://api.xingchiapi.com/v1",
  "inflight": 0,
  "lossless": true,
  "tenants": [
    {"name":"hermes","cap":100,"hard":80,"target":45,"keep_turns":30,"rpm":300,
     "requests":9,"folds":2,"folded_turns":203,"retries":0,"errors":3,
     "transcript_chars":23310,"prompt_tokens":14968,"cached_tokens":7424,
     "output_tokens":10,"cache_hit_ratio":0.496}
  ]
}
```

打开 `http://127.0.0.1:8788/admin/ui?token=$TS_ADMIN_TOKEN` 即可看到零依赖仪表盘：总量、每租户策略、折叠次数、重试、错误、缓存命中率。

---

## 11. 部署

### systemd（推荐）

```bash
sudo install -m 0755 turnshield /usr/local/bin/turnshield
sudo mkdir -p /etc/turnshield
sudo install -m 0600 config.json /etc/turnshield/config.json
sudo install -m 0600 /dev/null /etc/turnshield/env      # 密钥：XINGCHI_API_KEY=…
sudo install -m 0644 deploy/turnshield.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now turnshield
sudo systemctl status turnshield
```

单元已加固（`ProtectSystem=strict`、`NoNewPrivileges`、`SystemCallFilter`、`RestrictAddressFamilies`、只读配置路径），失败自动重启。

### Docker

```bash
docker build -t turnshield .
docker run -d --name turnshield -p 8788:8788 \
  -v "$PWD/config.json:/etc/turnshield/config.json:ro" \
  --env-file .env turnshield
```

### TLS

在 TurnShield 前面终止 TLS（nginx、Caddy、Traefik、云负载均衡）。管理端点应放在内网，或与业务 API 同等的 TLS + 认证边界之后。

### 扩展

服务是无状态的：可在负载均衡后运行 N 个副本。每租户只有限速桶与计数器，因此路由不均匀只影响计数精度，绝不影响折叠的正确性。

---

## 12. 运维手册

| 任务 | 命令 |
|---|---|
| 部署前校验配置 | `./turnshield -config config.json -check` |
| 不中断地应用配置变更 | 修改文件后 `kill -HUP $(pidof turnshield)` |
| 轮换客户端 key | 新 key 加入 `keys[]` → 重载 → 移除旧 key → 重载 |
| 轮换服务商 key | 更新 `upstream_key`（或环境变量）→ 重载 |
| 新增租户 | 追加到 `tenants[]` → 重载 |
| 优雅停止 | `systemctl stop turnshield`（排空在飞请求，预算 20 秒） |
| 容量检查 | `curl /admin/stats`、`curl /metrics` |
| 追踪单个请求 | 用 `X-Request-Id` 里的 `rid` 搜索日志 |

建议配置的告警：

- `rate(turnshield_retries_total[5m]) > 0` —— 服务商的计数方式与我们的假设出现偏差；
- `rate(turnshield_requests_total{status="5xx"}[5m]) > 0` —— 上游或网络异常；
- `turnshield_cache_read_tokens_total` 停滞而 prompt token 增长 —— 前缀在变化；
- `turnshield_upstream_seconds` p95 上升 —— 是服务商延迟，不是保护层延迟。

---

## 13. 性能

在 4 vCPU、300–500 并发、本地桩上游（含折叠）下实测：

| 工作负载 | 吞吐 | 延迟 | RSS |
|---|---|---|---|
| 72 KB 请求体、160 个计入轮次、每次请求都无损折叠 | **560 req/s** | p50 86 ms、p99 231 ms | ~38 MB |
| 30 轮请求体、不折叠 | **792 req/s** | p50 57 ms、p99 130 ms | ~25 MB |

折叠是 O(会话大小) 的纯内存操作，不做任何网络 I/O；成本是 JSON 渲染，而不是 token。二进制约 7.3 MB，静态链接，无运行时依赖。

---

## 14. 服务商身份与使用条款

许多中转站只接受其官方支持的交互式客户端，并且明文禁止冒充。由此得出两条规则：

1. **默认情况下 TurnShield 转发客户端真实的 `User-Agent`**（`user_agent` 为空），不编造任何身份。
2. **如果服务商公布了白名单，把 `user_agent` 设为你实际正在运行的客户端身份**，仅此而已。例如：

| 你实际运行 | `user_agent` |
|---|---|
| Codex CLI 0.170 | `codex_cli_rs/0.170.0` |
| OpenCode 2.4.4 | `opencode/2.4.4` |
| Hermes 0.19 | `hermes/0.19.0` |
| pi/omp | `pi/<版本>` |

**不要**填写其他厂商的客户端名，也不要为你并未运行的客户端添加相应的 `Originator`
头：那属于冒充，可能导致账号被封，而且服务商一旦收紧校验就会立刻失效。如果你的真实
客户端不在白名单内，请联系服务商或改用受支持的客户端，而不是伪装。

`extra_headers` 字段是为真实的协议需求准备的（例如需要
`OpenAI-Beta: responses=experimental`），不是用来伪造身份的。TurnShield 不内置任何
冒充性的默认值。

## 15. 安全模型

| 关注点 | 处理方式 |
|---|---|
| 密钥存放 | `${ENV}` 展开；按此使用时配置文件中不含密钥 |
| 日志泄露 | 永不记录密钥；只记录租户名、计数器、请求 id |
| 租户隔离 | 独立客户端 key、策略、配额；每租户独立服务商 key |
| 超大请求 | 硬上限 64 MiB，超出返回 `413` |
| 未知负载 | 原样转发，绝不解析后再编码 |
| 崩溃 | 每请求 panic 恢复；折叠的 bug 不会拖垮进程 |
| 滥用 | 每租户 `rpm` 与 `max_in_flight`；超限 `429` 并带 `Retry-After` |
| 管理面 | 未设置 `admin_token` 时关闭；token 使用常数时间比较；仪表盘把 token 放在 URL fragment，绝不放会进入浏览器历史或代理日志的查询参数 |
| 指标 | 仅回环可访问；来自其他地址必须携带管理 token |
| XSS | 仪表盘用 `textContent` 渲染租户数据（不做 HTML 拼接），并下发严格的 CSP |
| 日志卫生 | 配置错误绝不打印密钥内容；请求日志只含 id、租户名与计数 |
| 身份诚实 | `user_agent` 默认为透传，TurnShield 绝不冒充其他厂商客户端 |
| 文件系统 | systemd 单元只读运行，无 home 访问 |

---

## 16. 故障排查

| 现象 | 可能原因 | 处理 |
|---|---|---|
| `401 invalid_key` | 客户端 key 不在 `keys[]` | 加入 key 并 `SIGHUP` |
| `429 rate_limited` | 租户 `rpm` 过低 | 提高 `rpm` 或 `max_in_flight` |
| 客户端收到 `400 session_turn_limit_exceeded` | 服务商计数低于配置 | 降低 `hard`，保持 `retry_on_limit: true`；查看日志的 `turns_before` |
| 从不发生折叠 | 请求未达到 `hard` | 属正常；可临时降低 `hard` 验证 |
| 缓存命中始终为 0 | 提示太小，或每次前缀都变 | 使用稳定前缀；检查 `cache_key` 模式 |
| 某端点返回 `501`/`404` | 上游未实现该端点 | TurnShield 是透明的，错误来自服务商 |
| 流式像被缓冲 | 中间有代理在缓冲 | 在边缘确认 `X-Accel-Buffering: no`；TurnShield 每块都 flush |

---

## 17. 限制

- 旧轮次以转录**文本**到达，而非类型化工具块。内容完整；调用/结果结构只在 `keep_turns` 内保留。若工作负载依赖更早的结构，请提高 `keep_turns`。
- reasoning 项原样透传，但不渲染进转录（其载荷属于服务商私有格式）。
- `max_input_tokens` 使用「4 字节 ≈ 1 token」的估算：是安全网，不是精确分词器。
- 仅对 JSON 对象请求体执行折叠；其他内容原样转发。
- 只有当服务商返回 `usage` 时才有缓存数字。
- TurnShield 无法提高服务商的上限，只能让请求低于它。
- **当前轮次永远不会被折叠**。如果单个轮次本身就达到或超过上限（一次交互中包含数百次工具调用），
  守卫会保留它的结构化形态，并输出 `turnshield_oversize_requests_total` 与告警日志，而不是破坏请求。

---

## 18. 与插件式方案的对比

| | TurnShield | 插件式方案（Magpie 生态） |
|---|---|---|
| 形态 | 独立服务，任意客户端 | 某个宿主程序内的插件 |
| 信息保留 | **逐字保留，不丢任何内容** | 通常做摘要（有损） |
| 腾出空间的成本 | **0 次模型调用** | 额外摘要调用（token + 延迟） |
| 多用户 | 租户、配额、每租户指标 | 单机安装 |
| 缓存 | 前缀保留**并被实测** | 锚点/轮换，无每租户实测 |
| 恢复 | 轮次上限与瞬时错误自动重试 | 视插件而定 |
| 运维 | 指标、仪表盘、热重载、systemd、Docker | 宿主专属 |
| 适用场景 | 团队、共享网关、生产环境 | 单机桌面 |

---

## 19. 两道上限，一个盾牌

中转站同时限制**两个互相独立的计数器**，任一超限即拒绝：模型轮次（100）与用户消息数（20）。
只统计轮次的盾牌仍会死在由大量短用户消息组成的长对话上——而这正是编程 Agent 的典型形态。

| 配置 | 含义 | 默认 |
|---|---|---|
| `cap` / `hard` / `target` | 模型轮次上限、折叠触发点、保留窗口 | 100 / 80 / 45 |
| `user_cap` / `user_hard` / `user_target` | 用户消息上限、触发点、保留窗口 | 20 / 18 / 10 |

保留窗口同时受用户消息目标约束：若仍保留 45 轮，等于发送约 45 条用户消息，照样被拒。

## 20. 凭证池与故障转移

`upstream_keys` 是单一租户的凭证池，第一把为主键，其余在主键失败时按顺序尝试。
触发**停车（park）**的情形：

| 故障 | 停车时长 |
|---|---|
| 网络错误、`status_5xx` | `key_cooldown_seconds`（60 秒） |
| `status_429` | 2 分钟 |
| HTTP 400 携带 `billing_service_error`、`upstream_error`、`temporarily unavailable`、`overloaded` | `key_cooldown_seconds` |
| `openai_low_cache_paused`（缓存质量暂停） | 15 分钟 |
| `insufficient dedicated balance`、`billing_error`、配额或套餐故障 | 30 分钟 |

凭证健康按**凭证**而非租户记录：多个租户共用同一把密钥时状态一致，一个租户发现的故障不会被另一个忽略。

被停车的键只是被跳过，不会被删除，窗口结束后自动回到轮换。重试采用指数退避加抖动，
次数由 `transient_retry_max` 限制。所有决策都有指标：

```text
turnshield_key_failover_total{tenant,reason}
turnshield_cache_hit_ratio_bp{tenant}      # 万分比，中转站暂停阈值为 5500
turnshield_cache_low_total{tenant}
```

`GET /admin/stats` 会返回每个租户的凭证池状态，且**只暴露指纹，绝不暴露密钥**：

```json
"keys": [{"fingerprint":"39a00d29","healthy":false,"reason":"status_503","parked_for_ms":53966,"fails":1,"ok":0}]
```

## 21. 缓存质量，而不是缓存运气

该中转站会在提示缓存命中率低于 **55%** 时暂停账号调度（`429 openai_low_cache_paused`），
因此缓存行为属于生产问题，不是优化项。为此本盾牌：

- 转发客户端的 `session_id`、`x-client-request-id`、`originator`、`openai-beta` 请求头
  （它们决定中转站侧的缓存亲和性）；
- 无需折叠时完全不改动请求体；
- 当滚动命中率跌破中转站阈值时，每租户最多每 5 分钟告警一次。

---

## 22. Claude Code（Anthropic 协议）

Claude Code 使用 Anthropic Messages API（`/v1/messages`），而这类中转站只提供 Responses API。
本盾牌双向翻译，因此 Claude Code 同样享有折叠、上限、故障转移与指标：

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:8788
export ANTHROPIC_AUTH_TOKEN=shk_claude
```

| Anthropic | Responses | 说明 |
|---|---|---|
| `system` | `instructions` | 原样拼接 |
| `text` | `input_text` / `output_text` | 空块丢弃 |
| `image` | `input_image` | 重建 data URL |
| `tool_use` | `function_call` | 保留 `call_id`，下一轮能配对 |
| `tool_result` | `function_call_output` | 文本与块内容展平 |
| `tools` / `tool_choice` | `tools` / `tool_choice` | `any` → `required` |
| `thinking.budget_tokens` | `reasoning.effort` | ≤2048 low，≥8192 high |

`stop_sequences` 在 Responses 中没有对应字段，直接丢弃而不是发送未知字段。
`POST /v1/messages/count_tokens` 由本地估算回答：一旦打到中转站，既计入账号又不产生缓存，
正是把账号推向 55% 缓存暂停的原因。

---

## 23. 开发



```bash
make build      # 静态二进制
make test       # 单元 + 集成测试
make race       # 竞态检测
make fmt        # gofmt
make check      # 校验 config.json
make run        # 使用 config.json 运行
```

目录结构：

```
cmd/turnshield/        入口、命令行参数、SIGHUP 热重载、优雅退出
internal/config/       JSON 配置、环境变量展开、校验
internal/turns/        计数、无损改写、缓存 key、上限错误识别
internal/usage/        JSON 与 SSE 的 token/缓存统计
internal/server/       认证、限流、代理、重试、管理 API、仪表盘
internal/metrics/      零依赖 Prometheus 注册表
deploy/                加固的 systemd 单元
```

测试覆盖：两种协议的轮次计数、无损性（标记、100 KB 输出、图片）、多次折叠不重复、缓存 key 派生、usage 解析（JSON、嵌套、SSE、缺 prompt 计数）、认证、限速、流式透传、上限重试，以及经完整代理的无损性。

---

### 19.x 延迟分位数

`/admin/stats` 与仪表盘（`/admin/ui`）会按租户给出最近 200 次请求的四个阶段
p50 / p95 / max：

| 阶段 | 含义 |
|---|---|
| `prep` | TurnShield 解析、折叠、重新编码所花时间 |
| `upstream` | 上游返回响应头之前的耗时 |
| `ttfb` | 客户端看到第一个流式字节的耗时 |
| `total` | 整个请求（含流式回答） |

同样的数字以 `turnshield_latency_p50_ms`、`turnshield_latency_p95_ms` 导出到
Prometheus，带 `tenant` 与 `phase` 标签，便于对上游变慢直接告警，而不是靠用户抱怨判断。

另外：对偶尔中途卡住的服务商，建议把 `stream_idle_timeout_seconds` 设为 `60`–`90`。

### 19.x 延迟到底花在哪里

在真实服务商、约 8 万 token 会话下实测：

| 环节 | 耗时 |
|---|---|
| TurnShield 自身处理（解析 + 折叠 + 编码） | **0–1 毫秒** |
| 上游首字节 | 3–10 秒 |
| 上游流式尾部 | 0–180 秒（取决于服务商，波动很大） |
| `GET /v1/models` 探测：未命中 → 命中 | 1.09 秒 → **0.001 秒** |
| `GET /v1/props` 探测：未命中 → 命中 | 1.10 秒 → **0.001 秒** |

同一请求 A/B：直连 3.3 秒，经 TurnShield 2.5 秒，可见守卫本身不增加可测量的延迟。两个参数控制延迟：

- `probe_cache_seconds`（默认 30）：消除每轮的 models/props 往返。
- `first_byte_timeout_seconds`（默认 45）：挂起的上游调用会被中止并重试一次，最坏约 90 秒，而不是等满 `upstream_timeout`（10 分钟）。

如果客户端仍然觉得慢，原因在上游：首字节时间加上流式回答的时长。调参前先看请求日志里的 `prep_ms` / `upstream_ms` / `ttfb_ms`。

## 24. 客户端兼容性

TurnShield 依据路径判断协议，而不是依据客户端名称，因此任何使用受支持协议的客户端都能接入。

| 客户端 / 协议 | 路径 | 轮次上限保护 | 说明 |
|---|---|---|---|
| Codex CLI、Hermes、OpenCode、pi/omp、Cline、Kilo、Cursor（Responses API） | `/v1/responses` | **完整**（计数、无损折叠、缓存、重试） | 主要测试路径 |
| 任何使用 OpenAI Chat Completions 的客户端（大量 SDK、以 OpenAI 风格配置的 DeepSeek harness、本地 UI） | `/v1/chat/completions` | **完整** | 统计 assistant 块 + 每个 `tool_calls` 条目 |
| Anthropic Messages（Claude Code、Claude SDK） | `/v1/messages` | **无** —— 仅透明转发 | 外来协议请求体绝不被改写；目前没有轮次计数，遇到轮次上限仍会失败 |
| 其他（embeddings、models、厂商扩展） | 任意 `/v1/*` | 不适用 | 逐字节原样转发 |

实际使用规则：

1. 把客户端的 base URL 指向 TurnShield（`http://127.0.0.1:8788/v1`），并使用租户 key 而不是服务商 key。
2. 每个客户端使用独立租户，便于分离配额、策略与指标。
3. 把该租户的 `user_agent` 设为**你实际运行**的客户端（见 §14）。
4. Claude Code 需要 Anthropic 适配器才能获得轮次保护；在此之前它只是透传，不适合经过有轮次上限的服务商。

示例：一个 TurnShield 同时服务三个客户端。

```json
"tenants": [
  {"name":"codex",   "keys":["${KEY_CODEX}"],   "upstream_key":"${PROV}",
   "user_agent":"codex_cli_rs/0.170.0", "rpm":120, "max_in_flight":4},
  {"name":"hermes",  "keys":["${KEY_HERMES}"],  "upstream_key":"${PROV}",
   "user_agent":"hermes/0.19.0", "rpm":240, "max_in_flight":8, "hard":80, "target":45},
  {"name":"opencode","keys":["${KEY_OPENCODE}"],"upstream_key":"${PROV}",
   "user_agent":"opencode/2.4.4", "rpm":120, "hard":70, "target":35}
]
```

## 25. 模型列表回退、凭证粘性与本地循环保护

服务商的模型列表会随时变化：某个模型可能在下一次请求就从账户分组中消失，之后一直返回 `404 model_not_found`。

TurnShield 不内置任何模型名称：`models` 默认为空，由使用者在租户配置中自行登记主模型与回退列表。

```json
"models": ["gpt-6.1-sol", "gpt-6.3-astra"],
"model_park_seconds": 300,
"session_affinity": true,
"loop_guard_requests": 0,
"loop_guard_window_seconds": 10
```

| 机制 | 行为 |
|---|---|
| 模型回退 | 先尝试生效模型（`model` 固定或客户端所选）；收到 `404 model_not_found` / `not supported by any configured account` 时，在同一请求内依次尝试 `models` |
| 模型停用 | 被拒绝的模型在 `model_park_seconds`（默认 300）内被跳过，后续请求直接走回退，避免重复支付 404；成功后清除 |
| 会话粘性 | 对话（`prompt_cache_key`，其次 `session_id`，再次 `x-client-request-id`）固定到曾为其服务的凭证，使一个会话保持一个服务商提示缓存，而不是在轮换的凭证池中被打散；凭证被停用时自动回退到正常轮换 |
| 本地循环保护 | 可选开启（`loop_guard_requests > 0`）：窗口内相同载荷重复超过阈值时本地返回 `429 local_loop_guard` 与 `Retry-After`，避免触发服务商自己的循环检测 |
| 用户消息上限拒绝 | 因用户消息过多返回 `400` 时，按 `user_target`（而非仅按轮次）做更深的无损改写并重试一次 |
| 流重组重试 | 非流式客户端经 `stream_upstream` 服务时，若流在没有终止事件前结束，会在向客户端写出任何字节之前重试一次（带 `metadata.turnshield_retry` 标记） |
| 错误分类 | 上游失败在日志与 `turnshield_upstream_errors_total{class}` 中统一分类（`relay_fault`、`relay_5xx`、`rate_limit`、`cache_pause`、`billing`、`auth`、`model_missing`、`loop_guard`、`client_error`、`stream_incomplete`） |

热重载（`SIGHUP`）会在 key 列表内容变化时重建凭证池；内容不变时保留现有健康状态。

---

## 26. 许可证

MIT，见 `LICENSE`。

---

## 品牌素材

| 文件 | 用途 |
|---|---|
| `assets/mark.svg` | 纯图标，128×128 —— 应用图标、头像、favicon 源文件 |
| `assets/logo.svg` | 含字标的横向组合 |
| `assets/favicon.svg` | 32×32 favicon |
| `assets/icon.jpg` | 1024px 位图图标，用于商店、社交头像、市场页面 |
| `assets/banner.jpg` | 16:9 横幅，用于 GitHub 社交预览、博客头图、列表页 |

配色：盾形渐变 `#5eead4 → #38bdf8 → #818cf8`，底色 `#0b0e14`，字标 `#f1f5f9`，
副标题 `#7c8aa3`。图形含义：盾=守护，环形箭头=轮次预算，箭头方向=「继续工作，
不丢内容」。

## 与 Hermes 集成

Hermes 使用 Responses API，只需配置一个 provider 条目。把 provider 指向保护层，
并让真实服务商密钥只保存在 TurnShield 里：

```yaml
# ~/.hermes/config.yaml
provider: shield
model:
  default: gpt-6.3-astra
  provider: shield
  context_length: 1050000
  max_tokens: 128000
providers:
  shield:
    name: shield
    base_url: http://127.0.0.1:8788/v1
    key_env: TURNSHIELD_KEY          # shk_... 租户 key，不是服务商 key
    api_mode: codex_responses
    model: gpt-6.3-astra
    context_length: 1050000
    models: {gpt-6.3-astra: {}, gpt-6.1-sol: {}}
```

请在 TurnShield 自己的配置中把租户 `user_agent` 设为**你实际运行**的客户端（见 §14）。
保持默认空值时，Hermes 自己的 User-Agent 会原样转发。

```bash
# ~/.hermes/.env
TURNSHIELD_KEY=shk_hermes_...
# XINGCHI_API_KEY 已从 Hermes 移除：现在只存在于
# ~/.config/turnshield/env，由 turnshield 的 systemd 单元读取。
```

来自真实安装的两点提醒：

- 如果宿主端还有上下文引擎（例如 agent 内部的摘要式轮次守卫），请关闭它，让
  TurnShield 成为唯一的守卫——否则宿主可能在请求到达保护层之前就做了**有损**折叠。
  在 Hermes 中设置 `context.engine: compressor`。
- 启动顺序：给网关加一个 systemd drop-in，确保它在保护层之后启动。
  ```ini
  # ~/.config/systemd/user/hermes-gateway.service.d/after-turnshield.conf
  [Unit]
  After=turnshield.service
  Wants=turnshield.service
  ```

把线上 Hermes 网关切换到 TurnShield 后的实测：

| 指标 | 数值 |
|---|---|
| 到达保护层的请求 | 租户 `hermes`，`/v1/responses` 200 |
| 提示缓存 | `prompt=11698 cached=11517` -> **98.5% 命中** |
| Hermes 配置/.env 中的服务商密钥 | 无 |

## 请我喝一杯咖啡

TurnShield 完全免费，MIT 许可，不绑授权码、也没有付费版本。如果它帮你在凌晨救回了
一次中断的会话，欢迎请我喝杯咖啡。每一杯都让我很开心，而软件无论如何都保持免费。

**USDT — TRC20（TRON）**

```
TNh3pLRbxWDY2aowHLziqmkfwHFtK6whjA
```

不想花钱也完全没问题，同样很有帮助：反馈问题时附上失败请求的 JSON 日志行
（`rid`、`turns_before`、`turns_after`、状态码）且**不要**附带 API 密钥；分享你的
`/admin/stats` 数字让默认值更适合所有人；或者提交新的协议适配 PR。

---

英文文档: [README.md](README.md)
