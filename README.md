<p align="center">
  <img src="assets/logo.svg" alt="TurnShield" width="460">
</p>

# TurnShield

**A lossless, multi-tenant OpenAI-compatible gateway shield that keeps every request under a provider's per-request turn cap — without summarising, truncating or dropping a single byte of context.**

TurnShield sits between your clients and any OpenAI-compatible provider (Responses API or Chat Completions). It counts exactly what the provider counts, re-encodes older turns into a verbatim transcript when a request approaches the cap, preserves the prompt cache, retries once when the provider still refuses, and reports token/cache accounting per tenant.

It is a **standalone HTTP service** (single static binary, zero runtime dependencies), not a plugin for one specific host. Anything that can set a base URL can use it: Codex, OpenCode, Hermes, pi/omp, Cline, Kilo, Cursor, custom agents, scripts, `curl`.

---

## Table of contents

1. [The problem it solves](#1-the-problem-it-solves)
2. [What TurnShield is (and is not)](#2-what-turnshield-is-and-is-not)
3. [How it works](#3-how-it-works)
4. [Lossless folding](#4-lossless-folding)
5. [Prompt-cache handling](#5-prompt-cache-handling)
6. [Feature overview](#6-feature-overview)
7. [Quick start](#7-quick-start)
8. [Configuration reference](#8-configuration-reference)
9. [Endpoints, headers, metrics](#9-endpoints-headers-metrics)
10. [Admin API and dashboard](#10-admin-api-and-dashboard)
11. [Deployment](#11-deployment)
12. [Operations runbook](#12-operations-runbook)
13. [Performance](#13-performance)
14. [Provider identity and terms of service](#14-provider-identity-and-terms-of-service)
15. [Security model](#15-security-model)
16. [Troubleshooting](#16-troubleshooting)
17. [Limitations](#17-limitations)
18. [Comparison with plugin-based guards](#18-comparison-with-plugin-based-guards)
19. [Development](#19-development)
20. [Client compatibility](#20-client-compatibility)
21. [License](#21-license)

---

## 1. The problem it solves

Some gateways and relays (for example XingChi-style relays) enforce a **per-request model-turn cap**. They count, inside the body of each request:

- every assistant message block, plus
- every function/tool call item.

When the count crosses the limit, the request is refused with an HTTP 400 such as:

```
{"error":{"code":"session_turn_limit_exceeded","message":"…reached 100 model turns…"}}
```

This is a **per-request, stateless** limit. Rotating session ids or cache keys does not help. Long agent sessions therefore fail mid-task even though the model's context window is nowhere near full — a 1M-token window can still die at 100 turns because turns, not tokens, are counted.

Client-side compaction (summarising the conversation) "fixes" the error by throwing information away: file contents, command output, earlier instructions. That degrades model quality exactly when the task is most complex.

TurnShield solves the turn cap **without any information loss**.

---

## 2. What TurnShield is (and is not)

**It is:**

- a reverse proxy for OpenAI-compatible APIs with turn-budget awareness;
- a multi-tenant service (per-tenant keys, policies, quotas, metrics);
- a request rewriter that is careful about prompt caches;
- observable: Prometheus metrics, structured JSON logs, an admin API and a dashboard.

**It is not:**

- a model, a router, or a load balancer;
- a summariser — it never calls a model to make room;
- a Magpie/host plugin — it lives outside your client;
- a cache of model answers — LLM output is not idempotent, so it is never replayed.

---

## 3. How it works

```
┌──────────┐   Bearer shk_<tenant>   ┌────────────────────────────┐   Bearer <provider key>   ┌──────────────┐
│  client  │ ──────────────────────► │        TurnShield          │ ────────────────────────► │  provider    │
│ Codex    │                         │  1 authenticate tenant     │                           │  /v1/*       │
│ Hermes   │ ◄────────────────────── │  2 normalise protocol      │ ◄──────────────────────── │  (Responses  │
│ OpenCode │   SSE streamed as-is    │  3 count turns             │   JSON or SSE             │   or Chat)   │
└──────────┘                         │  4 lossless re-encode      │                           └──────────────┘
                                     │  5 forward + retry once    │
                                     │  6 record usage & cache    │
                                     └────────────────────────────┘
```

### Request lifecycle

1. **Authenticate.** The client's bearer token resolves to a tenant. Unknown or missing key ⇒ `401`. Per-tenant rate limit (`rpm`) and concurrency limit (`max_in_flight`) apply ⇒ `429`.
2. **Read the body** with a hard 64 MiB cap. Non-JSON bodies, `GET` calls and anything TurnShield does not understand are proxied **byte for byte**, so unknown traffic can never be corrupted.
3. **Normalise** (Responses API only): force `store:false`, drop `previous_response_id`, hoist `system`/`developer` items into `instructions`. Some gateways drop those roles from `input`; hoisting keeps them effective.
4. **Count** exactly what the provider counts: assistant blocks + function calls.
5. **Re-encode older turns** when the count reaches `hard` (see §4).
6. **Forward** with the tenant's upstream key and user agent; streaming responses are copied to the client with a flush per chunk (no buffering).
7. **Retry once** when the provider answers the turn-cap error (deeper re-encode) or a transient `429/5xx` (short backoff).
8. **Record** usage and cache numbers from the provider response (JSON or SSE) and expose them as metrics, logs and admin stats.

### Turn counting rules

| Wire format | Counted | Not counted |
|---|---|---|
| Responses | `role:"assistant"` message items, `function_call` items | `function_call_output`, user messages, images, reasoning items |
| Chat Completions | `role:"assistant"` messages (1 each) + each entry of `tool_calls` | `role:"tool"` results, user/system messages |

This matches the accounting these gateways use, so the shield's number is the number that decides acceptance.

---

## 4. Lossless folding

When a request would carry `hard` turns, TurnShield rewrites **older** turns into a verbatim transcript carried as ordinary user text:

```
Earlier conversation:

user: fix the failing build
assistant: checking the package first
call bash({"cmd":"go build ./..."})
result [call_1]: <the complete original output, every byte>
…
```

The folded item uses the ordinary Codex CLI shape
(`type:"message"`, `role:"user"`, `content:[{type:"input_text", …}]`) with no
gateway-specific marker.

Guarantees:

| Property | Detail |
|---|---|
| **No summarisation** | the text is the original content, not generated |
| **No truncation** | a 100 KB tool result stays 100 KB; one folded item never cuts a message, call or result |
| **No duplication** | a previous transcript is reused verbatim, so repeated folds neither nest nor duplicate |
| **Tool results preserved** | call arguments and outputs are rendered in order |
| **Images preserved** | `input_image` / `image_url` parts are carried as real content parts |
| **User instructions preserved** | every user message appears in order |
| **Recent window stays typed** | the last `keep_turns` counted turns keep real tool-call structure |
| **Zero model calls** | pure JSON rewriting: no extra cost, no extra latency |

The only thing that changes is the **shape** of old turns: they arrive as ordinary user text instead of typed tool blocks. The content is complete and the preamble reads as conversation history rather than a gateway annotation.

Measured proof (real provider):

- a 90-turn request whose oldest tool output contained a unique marker was forwarded as a **194,755-byte** body with the marker intact, `folded=75`, `turns=30`, `X-TurnShield-Lossless: 1`;
- a 100 KB single tool result survived folding byte for byte (unit test);
- after three consecutive folds every marker appeared **exactly once** (unit test).

---

## 5. Prompt-cache handling

Folding is cache-hostile if the prefix changes. TurnShield avoids that:

| Behaviour | Effect |
|---|---|
| Fold boundaries follow user turns | the prefix before the boundary stays byte-identical |
| Previous transcript reused verbatim | a new fold extends the prefix instead of restructuring it |
| `prompt_cache_key` passed through untouched (`cache_key: preserve`) | the provider keeps the same cache namespace |
| `cache_key: derive` | adds a stable `tsh_…` key when the client sends none (tenant + model + first user message) |
| Kept window stays structured | only the boundary moves, the tail keeps its shape |
| `store:false`, no `previous_response_id` | no server-side state that could invalidate the cache |

Cache accounting is read **from the provider**, for both JSON and SSE responses, including providers that omit the prompt counter (it is derived from `total_tokens - output_tokens`):

- `turnshield_prompt_tokens_total`, `turnshield_cache_read_tokens_total`, `turnshield_completion_tokens_total`;
- log line `{"msg":"usage","prompt_tokens":7489,"cached_tokens":3968,"cache_hit":0.5299,…}`;
- per-tenant hit ratio in `/admin/stats` and in the dashboard.

Observed against a real gateway with a repeated 7.5k-token prompt: `prompt=7489 cached=3968` → **53%** served from cache; aggregate per-tenant ratio after several requests: **49.6%**. Short prompts report 0 — the provider only caches beyond a size threshold, and TurnShield never invents numbers.

---

## 6. Feature overview

| Area | Capability |
|---|---|
| Turn budget | per-tenant `cap` / `hard` / `target` / `keep_turns`, exact provider-style counting |
| Lossless | verbatim re-encoding, item-boundary chunking, images kept, no duplication |
| Cache | prefix preserved, key preserve/derive, hit-ratio measured from provider usage |
| Retry | turn-limit refusal ⇒ deeper re-encode + retry once; `429/5xx` ⇒ one transient retry |
| Protocols | Responses API, Chat Completions, SSE streaming without buffering |
| Transparency | all `/v1/*` proxied (models, embeddings, future endpoints); unknown bodies untouched |
| Multi-tenant | keys, upstream key, UA, RPM, concurrency cap, extra headers, policy per tenant |
| Observability | Prometheus metrics, per-request JSON logs, request ids, admin JSON + dashboard |
| Operations | `SIGHUP` hot reload, graceful drain, panic recovery, config validation (`-check`) |
| Packaging | single binary, `Makefile`, Dockerfile, hardened systemd unit |

---

## 7. Quick start

### Build

```bash
git clone <your-fork> turnshield && cd turnshield
make build            # or: go build -trimpath -ldflags "-s -w" -o turnshield ./cmd/turnshield
./turnshield -version
```

### Minimal configuration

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

Every `${VAR}` is expanded from the environment at load time, so no secret needs to live in the file.

### Run

```bash
export XINGCHI_API_KEY=sk-...                # provider key
export TS_KEY_HERMES=shk_$(openssl rand -hex 16)   # key your client will use
export TS_ADMIN_TOKEN=$(openssl rand -hex 24)

./turnshield -config config.json -check       # validate only
./turnshield -config config.json              # run
```

### Point a client at it

```bash
export OPENAI_BASE_URL=http://127.0.0.1:8788/v1
export OPENAI_API_KEY=$TS_KEY_HERMES
```

Smoke test with `curl` (streaming, like a real agent):

```bash
curl -sN http://127.0.0.1:8788/v1/responses \
  -H "Authorization: Bearer $TS_KEY_HERMES" \
  -H "Content-Type: application/json" \
  -H "Accept: text/event-stream" \
  -d '{"model":"gpt-6.3-astra","stream":true,
       "input":[{"type":"message","role":"user",
                 "content":[{"type":"input_text","text":"say hi"}]}]}'
```

Check it is alive:

```bash
curl -s localhost:8788/healthz
curl -s localhost:8788/metrics | head
```

---

## 8. Configuration reference

### Top level

| Key | Type | Default | Meaning |
|---|---|---|---|
| `listen` | string | `:8788` | bind address |
| `upstream` | string | — (required) | provider base URL, e.g. `https://api.xingchiapi.com/v1` |
| `upstream_timeout` | duration | `10m` | whole-exchange timeout |
| `admin_token` | string | empty | enables `/admin/*`; empty disables the admin API |
| `probe_cache_seconds` | int | `30` | caches idempotent GET probes (`models`, `props`) so an agent does not pay an upstream round trip every turn; `0` disables |
| `first_byte_timeout_seconds` | int | `45` | how long to wait for upstream response headers before aborting and retrying once; turns a hung provider call into a fast failure instead of a multi-minute stall |
| `stream_idle_timeout_seconds` | int | `0` (off) | aborts a streamed answer that stops sending bytes for this long; set it (e.g. `90`) so a stalled provider stream does not hold a client for minutes |
| `defaults` | object | — | policy inherited by tenants |
| `tenants[]` | array | — (required) | at least one tenant |

Unknown keys are rejected at load time so typos fail fast instead of silently defaulting.

### Policy (in `defaults` or per tenant)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `cap` | int | `100` | the provider's hard per-request turn limit |
| `hard` | int | `cap-20` | re-encode when a request would carry this many turns |
| `target` | int | 45% of `cap` | turns left after a re-encode |
| `keep_turns` | int | `30` | recent turns kept fully structured |
| `retry_on_limit` | bool | `true` | retry once with a deeper re-encode when the provider refuses |
| `max_input_tokens` | int | `0` | optional context budget; `0` disables |
| `cache_key` | string | `preserve` | `preserve` or `derive` |

### Tenant

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string | — (required) | label used in metrics, logs and admin |
| `keys[]` | array | — | client bearer tokens; supports `${ENV}`. Optional when the client presents the configured upstream key directly (`upstream_key`); TurnShield recognizes either identity |
| `upstream_key` | string | — (required) | real provider key; supports `${ENV}` |
| `user_agent` | string | empty | empty = forward the client's own User-Agent; set it only to the identity of the client you actually run |
| `rpm` | int | `0` | requests per minute, `0` = unlimited |
| `max_in_flight` | int | `0` | concurrent requests per tenant, `0` = unlimited |
| `extra_headers` | object | `{}` | extra upstream headers (e.g. `Originator`) |
| `upstream_keys[]` | array | — | credential pool; failing keys are parked (see §20) |
| `model` | string | empty | pin the model for every request from this tenant |
| `models[]` | array | empty | ordered fallback models tried when the relay refuses the requested model as unknown |
| `model_park_seconds` | int | `300` | how long a refused model is skipped before it is tried again |
| `stream_upstream` | bool | `false` | serve a non-streaming client by streaming upstream and reassembling |
| `redact_secrets` | bool | `false` | replace API keys, tokens, private keys, password assignments and arbitrary random-looking tokens (any prefix, mixed letters/digits or long hex) with `[[TS_SECRET_n]]` placeholders before they leave the shield, then restore them in the reply; best effort, the rest of the prompt is still visible upstream. A top-level `redact_secrets` boolean overrides every tenant when set |
| `redact_patterns[]` | array | `[]` | extra Go regular expressions applied when `redact_secrets` is on; every match becomes a placeholder and is restored in the reply, so keys with any format can be hidden regardless of their prefix; invalid or empty patterns fail config load |
| `session_affinity` | bool | `true` | pin a conversation to the credential that served it (one prompt cache per session) |
| `loop_guard_requests` | int | `0` | refuse the same payload after this many repeats in the window; `0` disables |
| `loop_guard_window_seconds` | int | `10` | window for `loop_guard_requests` |
| policy fields | — | inherited | `cap`, `hard`, `target`, `keep_turns`, `retry_on_limit`, `max_input_tokens`, `cache_key` |

### Tuning guidance

| Symptom | Adjustment |
|---|---|
| provider refuses occasionally at the cap | lower `hard` (e.g. 70), keep `retry_on_limit: true` |
| requests still large but under cap | raise `hard`/`target` slightly; watch tokens, not turns |
| long tool-heavy turns take long to fold | raise `keep_turns` for structure, lower `target` for headroom |
| context-focused workloads (large files in prompt) | set `max_input_tokens` (e.g. `260000`) |

---

### Optional Rust TLS transport sidecar

For upstream connections whose TLS fingerprint must follow the Rust/OpenSSL
stack used by Codex CLI, set top-level
`"upstream_transport": "http://127.0.0.1:8790"` and run
`./ts-transport --listen 127.0.0.1:8790` (built with `make transport`). The
sidecar uses vendored OpenSSL through `native-tls` without ALPN/HTTP2, matching
the observed Codex JA3 fingerprint; it streams the reply back over HTTP/1.1.
TurnShield keeps all authentication, turn counting, folding, cache, redaction,
retry and accounting logic in Go; it only sends the final request to the sidecar.
If the sidecar is unreachable, Go falls back to the direct transport.

## 9. Endpoints, headers, metrics

### Endpoints

| Method & path | Purpose |
|---|---|
| `ANY /v1/*` | proxied upstream (responses, chat/completions, models, embeddings, …) |
| `GET /healthz`, `/readyz` | liveness: status, uptime, tenant count, in-flight |
| `GET /metrics` | Prometheus text; loopback callers only, or the admin token from a network address |
| `GET /admin/stats` | per-tenant JSON counters (admin token) |
| `GET /admin/tenants` | effective policy per tenant (admin token) |
| `GET /admin/ui` | dependency-free dashboard; paste the admin token in the page (kept in the URL fragment, sent only as an `Authorization` header) |

### Response headers added by TurnShield

| Header | Meaning |
|---|---|
| `X-TurnShield-Version` | service version |
| `X-TurnShield-Turns` | counted turns after re-encoding (what the provider sees) |
| `X-TurnShield-Turns-Before` | counted turns before re-encoding |
| `X-TurnShield-Folded` | turns moved into the transcript |
| `X-TurnShield-Kept-Turns` | recent turns kept structured after re-encoding |
| `X-TurnShield-Transcript-Chars` | characters moved into the verbatim transcript |
| `X-TurnShield-Model` | model actually sent upstream (after pin or fallback) |
| `X-TurnShield-Lossless` | `1` when a lossless re-encode happened |
| `X-TurnShield-Retry` | `1` when the retry path was used |
| `X-Request-Id` | request id, also present in logs |

### Metrics

| Metric | Type | Labels |
|---|---|---|
| `turnshield_requests_total` | counter | `tenant`, `protocol`, `status` |
| `turnshield_folds_total` | counter | `tenant` |
| `turnshield_folded_turns_total` | counter | `tenant` |
| `turnshield_transcript_chars_total` | counter | `tenant` |
| `turnshield_retries_total` | counter | `tenant` |
| `turnshield_secrets_redacted_total` | counter | `tenant` |
| `turnshield_transient_retries_total` | counter | `tenant`, `reason` |
| `turnshield_model_failover_total` | counter | `tenant` |
| `turnshield_upstream_errors_total` | counter | `tenant`, `class` |
| `turnshield_loop_guard_total` | counter | `tenant` |
| `turnshield_prompt_tokens_total` | counter | `tenant` |
| `turnshield_cache_read_tokens_total` | counter | `tenant` |
| `turnshield_completion_tokens_total` | counter | `tenant` |
| `turnshield_upstream_seconds` | histogram | — |
| `turnshield_uptime_seconds` | gauge | — |

The per-tenant `errors` counter in `/admin/stats` counts only actionable faults:
`5xx`, `401`, `403` and `429`. Upstream `404`s are normal probe traffic (clients
guess `/v1/props`, `/v1/models/<unknown>`) and are visible in
`turnshield_requests_total` without inflating the error counter.

### Logs

One JSON line per request and one per usage report:

```json
{"level":"INFO","msg":"request","rid":"9f2c…","tenant":"hermes","path":"/v1/responses",
 "protocol":"responses","status":200,"turns_before":91,"turns_after":44,
 "folded_turns":47,"retried":false,"transcript_chars":18234,"lossless":true,
 "duration_ms":8123}
{"level":"INFO","msg":"usage","rid":"9f2c…","tenant":"hermes","prompt_tokens":7489,
 "cached_tokens":3968,"cache_hit":0.5299,"output_tokens":57,
 "turns_before":91,"turns_after":44}
```

Keys are never logged.

---

## 10. Admin API and dashboard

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

Open `http://127.0.0.1:8788/admin/ui?token=$TS_ADMIN_TOKEN` for a zero-dependency dashboard: totals, per-tenant policy, folds, retries, errors, cache-hit ratio.

---

## 11. Deployment

### systemd (recommended)

```bash
sudo install -m 0755 turnshield /usr/local/bin/turnshield
sudo mkdir -p /etc/turnshield
sudo install -m 0600 config.json /etc/turnshield/config.json
sudo install -m 0600 /dev/null /etc/turnshield/env      # secrets: XINGCHI_API_KEY=…
sudo install -m 0644 deploy/turnshield.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now turnshield
sudo systemctl status turnshield
```

The unit ships hardened (`ProtectSystem=strict`, `NoNewPrivileges`, `SystemCallFilter`,
`RestrictAddressFamilies`, read-only config path) and restarts on failure.

### Docker

```bash
docker build -t turnshield .
docker run -d --name turnshield -p 8788:8788 \
  -v "$PWD/config.json:/etc/turnshield/config.json:ro" \
  --env-file .env turnshield
```

### TLS

Terminate TLS in front of TurnShield (nginx, Caddy, Traefik, cloud LB). Keep the
admin endpoint on an internal network or behind the same TLS + auth boundary.

### Scaling

The service is stateless: run N replicas behind a load balancer. State per tenant
is only rate-limit buckets and counters, so uneven routing costs accuracy of
counters, never correctness of folding.

---

## 12. Operations runbook

| Task | Command |
|---|---|
| Validate config before deploy | `./turnshield -config config.json -check` |
| Apply config changes without downtime | edit file, then `kill -HUP $(pidof turnshield)` |
| Rotate a client key | add the new key to `keys[]`, reload, remove the old one, reload |
| Rotate the provider key | update `upstream_key` (or the env var), reload |
| Add a tenant | append to `tenants[]`, reload |
| Graceful stop | `systemctl stop turnshield` (drains in-flight requests, 20 s budget) |
| Capacity check | `curl /admin/stats`, `curl /metrics` |
| Trace one request | grep the `rid` from `X-Request-Id` in logs |

Alerts worth configuring:

- `rate(turnshield_retries_total[5m]) > 0` — the provider's counting drifted from ours;
- `rate(turnshield_requests_total{status="5xx"}[5m]) > 0` — upstream or network trouble;
- `turnshield_cache_read_tokens_total` flat while prompt tokens grow — cache prefix is changing;
- `turnshield_upstream_seconds` p95 rising — provider latency, not shield latency.

---

## 13. Performance

Measured on 4 vCPU, 300–500 concurrent requests, local stub upstream (folding included):

| Workload | Throughput | Latency | RSS |
|---|---|---|---|
| 72 KB bodies, 160 counted turns, lossless fold every request | **560 req/s** | p50 86 ms, p99 231 ms | ~38 MB |
| 30-turn bodies, no fold | **792 req/s** | p50 57 ms, p99 130 ms | ~25 MB |

Folding is O(size of conversation) and does no network I/O; the cost is JSON
rendering, not tokens. The binary is ~7.3 MB, statically linked, no runtime
dependencies.

---

## 14. Provider identity and terms of service

Many relays only accept traffic from the interactive clients they officially
support, and some forbid clients that pretend to be something they are not. Two
rules follow:

1. **By default TurnShield forwards the client's real `User-Agent`** (`user_agent`
   is empty). Nothing is invented.
2. **If your provider publishes an allowlist, set `user_agent` to the identity of
   the client you are actually running** — and nothing else. For example:

| You run | `user_agent` |
|---|---|
| Codex CLI 0.170 | `codex_cli_rs/0.170.0` |
| OpenCode 2.4.4 | `opencode/2.4.4` |
| Hermes 0.19 | `hermes/0.19.0` |
| pi/omp | `pi/<version>` |

Do **not** set another vendor's client name, and do not add a matching
`Originator` header for a client you are not running: that is impersonation, it can
get your account banned, and it breaks the moment the provider tightens its
checks. If your real client is not on the provider's list, ask the provider or use
a client that is — do not disguise it.

The `extra_headers` field exists for genuine protocol needs (a provider that wants
`OpenAI-Beta: responses=experimental`), not for identity spoofing. TurnShield
ships no impersonating default.

## 15. Security model

| Concern | Handling |
|---|---|
| Secret storage | `${ENV}` expansion; config holds no secrets when used this way |
| Key leakage in logs | keys are never logged; only tenant names, counters and request ids |
| Tenant isolation | separate client keys, policies, quotas; upstream key per tenant |
| Oversized requests | 64 MiB hard cap; oversized bodies rejected with `413` |
| Unknown payloads | proxied untouched, never parsed and re-encoded |
| Crashes | panic recovery per request; a fold bug cannot take the process down |
| Abuse | per-tenant `rpm` and `max_in_flight`; `429` with `Retry-After` |
| Admin surface | disabled unless `admin_token` is set; token compared in constant time; the dashboard keeps it in the URL fragment, never in a query string that would leak through history/proxy logs |
| Metrics | loopback only; from any other address the admin token is required |
| XSS | the dashboard renders tenant data with `textContent` (no HTML interpolation) and ships a strict CSP |
| Log hygiene | config errors never print key material; request logs carry ids, tenant names and counters only |
| Identity honesty | `user_agent` defaults to pass-through and TurnShield never impersonates another vendor's client |
| Filesystem | systemd unit runs read-only with no home access |

---

## 16. Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| `401 invalid_key` | client key not in `keys[]` | add the key, `SIGHUP` |
| `429 rate_limited` | tenant `rpm` too low | raise `rpm` or `max_in_flight` |
| `400` with `session_turn_limit_exceeded` reaching the client | provider counts lower than configured | lower `hard`, keep `retry_on_limit: true`; check the log's `turns_before` |
| Folds never happen | request under `hard` | expected; lower `hard` to test |
| Cache hit stays 0 | prompt small, or prefix changing every request | send stable prefixes; check `cache_key` mode |
| `501`/`404` from upstream on an endpoint | upstream does not implement it | TurnShield is transparent; the error comes from the provider |
| Streaming feels buffered | client/proxy in between buffering | confirm `X-Accel-Buffering: no` at your edge; TurnShield flushes every chunk |

---

## 17. Limitations

- Old turns arrive as transcript **text**, not typed tool blocks. Content is complete; call/result structure is preserved only inside `keep_turns`. Raise `keep_turns` if a workload depends on older structure.
- Reasoning items are passed through as-is but not rendered into the transcript (their payload is provider-private).
- `max_input_tokens` uses a 4-bytes-per-token estimate: a safety net, not an exact tokenizer.
- Only JSON object bodies are folded; everything else is proxied untouched.
- Cache numbers exist only if the provider reports `usage`.
- TurnShield cannot raise a provider's cap; it can only keep requests under it.
- The **current turn is never folded**. If a single turn is itself at or above the
  cap (hundreds of tool calls in one exchange), the guard keeps it structured and
  emits `turnshield_oversize_requests_total` plus a warning log instead of
  breaking the request.

---

## 18. Comparison with plugin-based guards

| | TurnShield | Plugin-style guards (Magpie ecosystem) |
|---|---|---|
| Form | standalone service, any client | plugin inside one host app |
| Information retention | **verbatim, nothing dropped** | usually summarised (lossy) |
| Cost of making room | **0 model calls** | extra summarisation call (tokens + latency) |
| Multi-user | tenants, quotas, per-tenant metrics | per installation |
| Cache | prefix preserved **and measured** | anchors/rotation, not measured per tenant |
| Recovery | automatic retry on turn-cap **and** transient faults | varies by plugin |
| Credentials | pool per tenant, failed key parked, failover inside one request | pools whole plans per installation |
| Caps | model turns **and** user messages | model turns (plugin default) |
| Cache | hit rate measured per tenant, warning before the provider pauses | not measured |
| Claude Code | Anthropic Messages translated to Responses, streaming included | host-dependent |
| Operations | metrics, dashboard, hot reload, systemd, Docker | host-specific |
| Best fit | teams, shared gateways, production | single desktop install |

---

## 19. Two caps, one shield

The relay caps **two independent counters**, and a request is refused when either
is exceeded: model turns (100) and user messages (20). A shield that counts only
turns still dies on a long conversation made of short user messages, which is
exactly what a coding agent produces.

| Setting | Meaning | Default |
|---|---|---|
| `cap` / `hard` / `target` | model-turn ceiling, fold trigger, kept window | 100 / 80 / 45 |
| `user_cap` / `user_hard` / `user_target` | user-message ceiling, trigger, kept window | 20 / 18 / 10 |

```json
"tenants": [{
  "name": "pi",
  "keys": ["shk_pi"],
  "upstream_keys": ["${XINGCHI_KEY_A}", "${XINGCHI_KEY_B}"],
  "key_cooldown_seconds": 60,
  "transient_retry_max": 2,
  "user_cap": 20, "user_hard": 18, "user_target": 10
}]
```

The kept window is bounded by the user-message target as well, because folding to
45 turns would still send about 45 user messages and be refused.

## 20. Credential pools and failover

`upstream_keys` is a credential pool for one tenant. The first key is primary
and stays primary between requests; the rest are tried only when it fails.
Proactive rotation across healthy keys is intentionally not done, because
providers flag multi-key rotation. A key is **parked** for a cooldown window on:

| Fault | Parked for |
|---|---|
| network error, `status_5xx` | `key_cooldown_seconds` (60 s) |
| `status_429` | 2 minutes |
| HTTP 400 carrying `billing_service_error`, `upstream_error`, `temporarily unavailable`, `overloaded` | `key_cooldown_seconds` |
| `openai_low_cache_paused` (cache-quality pause) | 15 minutes |
| `insufficient dedicated balance`, `billing_error`, quota or plan faults | 30 minutes |

Credential health is tracked per **credential**, not per tenant: two tenants that
share a key always agree about it, so a fault seen by one is never ignored by the
other.

A parked key is skipped, not deleted: it returns to configured order when the
window ends. Requests are retried with exponential backoff and jitter, bounded by
`transient_retry_max`. Every decision is exported:

```text
turnshield_key_failover_total{tenant,reason}
turnshield_cache_hit_ratio_bp{tenant}      # basis points, provider pause is 5500
turnshield_cache_low_total{tenant}
```

`GET /admin/stats` reports the pool per tenant. Only a short fingerprint of each
credential is ever exposed, never the key:

```json
"keys": [{"fingerprint":"39a00d29","healthy":false,"reason":"status_503","parked_for_ms":53966,"fails":1,"ok":0}]
```

## 21. Cache quality, not cache luck

This relay pauses an account whose prompt-cache hit rate falls under **55%**
(`429 openai_low_cache_paused`), so cache behaviour is a production concern, not
an optimisation. The shield therefore:

- forwards the client's `session_id`/`session-id`, `x-client-request-id`,
  `originator`, `x-codex-*` and `openai-beta` headers (they drive provider-side
  cache affinity);
- keeps the request body untouched when no fold is needed;
- warns, at most every five minutes per tenant, when the running hit rate drops
  under the provider's own threshold.

---

## 22. Claude Code (Anthropic protocol)

Claude Code speaks the Anthropic Messages API (`/v1/messages`); these relays only
speak the Responses API. The shield translates in both directions, so Claude Code
gets the same fold, caps, failover and metrics as every other client:

```json
"tenants": [{
  "name": "claude-code",
  "keys": ["shk_claude"],
  "upstream_key": "${XINGCHI_KEY}",
  "model": "gpt-6.3-astra"
}]
```

Point Claude Code at it:

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:8788
export ANTHROPIC_AUTH_TOKEN=shk_claude
```

What survives the translation:

| Anthropic | Responses | Notes |
|---|---|---|
| `system` (string or blocks) | `instructions` | joined verbatim |
| `messages[].content[].text` | `input_text` / `output_text` | empty blocks dropped |
| `image` (base64 or URL) | `input_image` | data URL rebuilt |
| `tool_use` | `function_call` | `call_id` preserved, so the next turn pairs up |
| `tool_result` | `function_call_output` | text and block content flattened |
| `tools[]` / `tool_choice` | `tools[]` / `tool_choice` | `any` → `required`, `tool` → named function |
| `thinking.budget_tokens` | `reasoning.effort` | ≤2048 low, ≥8192 high, else medium |
| `stream: true` | SSE rewritten | text deltas, `input_json_delta`, `tool_use` blocks |

`stop_sequences` has no Responses equivalent and is dropped rather than sent as an
unknown field. `POST /v1/messages/count_tokens` is answered locally: a probe that
reaches the relay counts against the account and caches nothing, which is exactly
what pushes an account toward the 55% cache pause.

---

## 23. Development



```bash
make build      # static binary
make test       # unit + integration tests
make race       # race detector
make fmt        # gofmt
make check      # validate config.json
make run        # run with config.json
```

Layout:

```
cmd/turnshield/        entrypoint, flags, SIGHUP reload, graceful shutdown
internal/config/       JSON config, env expansion, validation
internal/turns/        counting, lossless re-encoding, cache key, limit-error detection
internal/usage/        token/cache accounting for JSON and SSE
internal/server/       auth, limits, proxy, retries, admin API, dashboard
internal/metrics/      dependency-free Prometheus registry
deploy/                hardened systemd unit
```

Test coverage includes: turn counting per protocol, losslessness (marker, 100 KB
output, images), repeated folds without duplication, cache-key derivation, usage
parsing (JSON, nested, SSE, missing prompt counter), auth, rate limiting,
streaming pass-through, retry-on-limit, and losslessness through the full proxy.

---

### 19.x Latency percentiles

`/admin/stats` and the dashboard (`/admin/ui`) report, per tenant, the last 200
requests as p50 / p95 / max for four phases:

| phase | meaning |
|---|---|
| `prep` | time TurnShield spends parsing, folding and re-encoding |
| `upstream` | provider time until response headers arrive |
| `ttfb` | time until the client sees the first streamed byte |
| `total` | whole request, including the streamed answer |

The same numbers are exported to Prometheus as
`turnshield_latency_p50_ms` and `turnshield_latency_p95_ms` with
`tenant` and `phase` labels, so you can alert on provider slowness instead of
guessing from user complaints.

Also: `stream_idle_timeout_seconds` is now recommended at `60`–`90` for providers
that occasionally stall mid-stream.

### 19.x Where the latency actually goes

Measured against a real provider with an 80k-token conversation:

| Component | Time |
|---|---|
| TurnShield preparation (parse + fold + encode) | **0–1 ms** |
| Upstream time to first byte | 3–10 s |
| Upstream stream tail | 0–180 s (provider dependent, highly variable) |
| `GET /v1/models` probe, cache miss → hit | 1.09 s → **0.001 s** |
| `GET /v1/props` probe, cache miss → hit | 1.10 s → **0.001 s** |

The shield adds no measurable latency: an A/B of the same request gave 3.3 s direct
and 2.5 s through the shield. Two knobs control it:

- `probe_cache_seconds` (default 30) removes the per-turn model/props round trips.
- `first_byte_timeout_seconds` (default 45) aborts a hung upstream call and retries
  it once, so a stalled provider costs ~90 s worst case instead of the full
  `upstream_timeout` (10 minutes).

If a client still feels slow, the cause is upstream: time to first byte plus the
length of the streamed answer. Check `prep_ms`/`upstream_ms`/`ttfb_ms` in the
request log before tuning anything else.

## 24. Client compatibility

TurnShield reads the wire shape from the path, not from the client name, so any
client that speaks one of the supported protocols can use it.

| Client / protocol | Path | Turn-cap protection | Notes |
|---|---|---|---|
| Codex CLI, Hermes, OpenCode, pi/omp, Cline, Kilo, Cursor (Responses API) | `/v1/responses` | **full** (count, lossless fold, cache, retry) | the main tested path |
| Anything using OpenAI Chat Completions (many SDKs, DeepSeek harness if configured OpenAI-style, local UIs) | `/v1/chat/completions` | **full** | counts assistant blocks + each `tool_calls` entry |
| Anthropic Messages (Claude Code, Claude SDKs) | `/v1/messages` | **none** — transparent proxy only | foreign bodies are never rewritten; no turn counting yet, so a provider cap would still bite |
| Everything else (embeddings, models, vendor extensions) | any `/v1/*` | none (not applicable) | forwarded byte for byte |

Practical rules:

1. Point the client's base URL at TurnShield (`http://127.0.0.1:8788/v1`) and give
   it the tenant key instead of the provider key.
2. Give each client its own tenant so quotas, policy and metrics stay separate.
3. Set that tenant's `user_agent` to the client you actually run (§14).
4. Claude Code needs an Anthropic adapter before it gains the turn-cap protection;
   until then it is plain pass-through and should not be used through a
   turn-capped provider.

Example: one TurnShield serving three clients.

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

## 25. Model roster fallback, sticky credentials, and the local loop guard

The relay's roster changes without notice: a model can disappear from an account
group between two turns and answer `404 model_not_found` from then on.

TurnShield ships no model names: `models` is empty by default and the operator
registers the primary model and any fallback list in the tenant config.

```json
"models": ["gpt-6.1-sol", "gpt-6.3-astra"],
"model_park_seconds": 300,
"session_affinity": true,
"loop_guard_requests": 0,
"loop_guard_window_seconds": 10
```

| Mechanism | Behaviour |
|---|---|
| model fallback | the effective model (`model` pin or the client's choice) is tried first; on `404 model_not_found` / `not supported by any configured account` the shield tries the next model in `models` inside the same request |
| model parking | a refused model is skipped for `model_park_seconds` (default 300) so the next request goes straight to the fallback instead of paying the 404 again; the entry is cleared on success |
| session affinity | a conversation (`prompt_cache_key`, then `session_id`/`session-id`, then `x-client-request-id`, then `x-codex-window-id`) is pinned to the credential that served it, so one session keeps one provider-side prompt cache instead of splitting it across a rotating pool; a parked credential falls back to configured order |
| official Codex shape | requests detected as official Codex keep their original body fields and headers; TurnShield does not add synthetic session headers or normalize them |
| local loop guard | opt-in (`loop_guard_requests > 0`): the same payload repeated more than the threshold inside the window is refused locally with `429 local_loop_guard` and `Retry-After`, instead of tripping the relay's own loop detector |
| user-message refusal | a `400` refusal for too many user messages triggers a deeper re-encode bounded by `user_target` (not only by turns) and one retry |
| stream reassembly retry | when a non-streaming client is served through `stream_upstream`, a stream that ends before its terminal event is retried once (with a `metadata.turnshield_retry` marker) before any byte is written to the client |
| error classes | upstream failures are classified once (`relay_fault`, `relay_5xx`, `rate_limit`, `cache_pause`, `billing`, `auth`, `model_missing`, `loop_guard`, `client_error`, `stream_incomplete`) in logs and `turnshield_upstream_errors_total{class}` |

Hot reload (`SIGHUP`) rebuilds a credential pool when the key list content
changes, while a reload with unchanged credentials keeps the live health state.

---

## 26. License

MIT. See `LICENSE`.

---

## Brand assets

| File | Use |
|---|---|
| `assets/mark.svg` | icon only, 128×128 — app icon, avatar, favicon source |
| `assets/logo.svg` | horizontal lockup with the wordmark |
| `assets/favicon.svg` | 32×32 favicon |
| `assets/icon.jpg` | 1024px raster icon for stores, social profiles, marketplaces |
| `assets/banner.jpg` | 16:9 banner for GitHub social preview, blog headers, listings |

Colours: shield gradient `#5eead4 → #38bdf8 → #818cf8` on a `#0b0e14` tile,
wordmark `#f1f5f9`, subtitle `#7c8aa3`. The mark is a shield outline containing a
single looping turn arrow: a shield for the guard, the loop for the turn budget,
the arrow for "continue the work, nothing lost".

## Using it with Hermes

Hermes speaks the Responses API, so it only needs a provider entry. Point it at the
shield and keep the real provider key inside TurnShield:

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
    key_env: TURNSHIELD_KEY          # shk_... tenant key, not the provider key
    api_mode: codex_responses
    model: gpt-6.3-astra
    context_length: 1050000
    models: {gpt-6.3-astra: {}, gpt-6.1-sol: {}}
```

Set the tenant's `user_agent` in TurnShield's own config to the client you really
run (see §14). With the default empty value, Hermes' own User-Agent is forwarded
unchanged.

```bash
# ~/.hermes/.env
TURNSHIELD_KEY=shk_hermes_...
# XINGCHI_API_KEY is gone from Hermes: it now lives only in
# ~/.config/turnshield/env, read by the turnshield systemd unit.
```

Two notes from a live install:

- If the host also runs a context engine (for example a summarising turn guard
  inside the agent), disable it and let TurnShield be the single guard, otherwise
  the host may fold lossily before the request ever reaches the shield. In Hermes
  set `context.engine: compressor`.
- Ordering: give the gateway a systemd drop-in so it starts after the shield.
  ```ini
  # ~/.config/systemd/user/hermes-gateway.service.d/after-turnshield.conf
  [Unit]
  After=turnshield.service
  Wants=turnshield.service
  ```

Observed after switching a live Hermes gateway to TurnShield:

| Metric | Value |
|---|---|
| Requests reaching the shield | tenant `hermes`, `/v1/responses` 200 |
| Prompt cache | `prompt=11698 cached=11517` -> **98.5% hit** |
| Provider key inside Hermes config/.env | none |

## Buy me a coffee

TurnShield is free and MIT-licensed — no strings attached, no licence keys, no
paid tier. If it saved you from a dead agent session at 2 a.m., you are very
welcome to buy me a coffee. Every cup genuinely makes my day, and the software
stays free either way.

**USDT — TRC20 (TRON)**

```
TNh3pLRbxWDY2aowHLziqmkfwHFtK6whjA
```

Prefer to help without spending anything? That is just as valuable: report a bug
with the failing request's JSON log line (`rid`, `turns_before`, `turns_after`,
status) and **without** API keys, share your `/admin/stats` numbers so the
defaults get better for everyone, or send a pull request with a new protocol
adapter.

---

Chinese documentation: [README.zh-CN.md](README.zh-CN.md)
