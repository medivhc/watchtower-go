# 集成注册表（W-I3 / W-I4 共用）

本文件是巡检器的输入。巡检器只读取 Markdown 中 `yaml` / `yml` 围栏块里的
`services` 列表，其余文字仅供人阅读；一个文件可以有多个围栏块，也支持
`services: [{...}, {...}]` 行内写法。

```yaml
services:
  - name: nexus
    base_url: http://127.0.0.1:8080
    health: /healthz
    metrics: /metrics
    trace: /traces
  - name: easytier
    base_url: http://127.0.0.1:8081
    health: /healthz
    metrics: /metrics
    trace: /traces
```

## 字段约定

| 字段 | 必填 | 说明 |
|---|---|---|
| `name` | 是 | 服务名，`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`；全局唯一；用于 `watchtower:<name>` 工作包 |
| `base_url` | 是 | 仅支持 `http://` 或 `https://`，必须带主机名 |
| `health` | 否 | 健康检查路径或绝对 URL；缺省 `/healthz`；相对路径拼到 `base_url` 后 |
| `metrics` | 否 | 指标路径或绝对 URL；仅记录到状态文件，不参与探测 |
| `trace` | 否 | 链路追踪路径或绝对 URL；仅记录到状态文件，不参与探测 |

## 巡检行为

- 按 `-interval`（默认 30s）逐个 GET `health`，只有 HTTP 200 算成功；
- 每个服务独立累计连续失败次数，成功一次即清零；连续 `-fail-threshold`（默认 2）次
  失败判定异常；
- 异常“首次跨过阈值”时，向 `-platoon-url` 的 `/api/redispatch` POST：

  ```json
  {
    "work_package": "watchtower:<name>",
    "reason": "health check failed",
    "service": "<name>",
    "detail": "GET <health-url>: <错误信息>"
  }
  ```

  若环境变量 `PLATOON_TOKEN` 非空，会带 `Authorization: Bearer <token>`；
  网络错误、429、5xx 会有限重试（`-retry`，默认 2 次，线性退避）；
- 服务持续异常但已重派过时，不会每轮重复重派；恢复健康后计数与重派记录清零，
  下次再连续失败会重新触发；
- 每轮结果原子写入 `-state` 指定文件，并向 stdout 输出 `kind=probe` /
  `kind=redispatch` 的 JSON 行。

## 使用示例

```sh
# 从默认 docs/integration-registry.md 读取，只跑一轮（演示）
go run ./cmd/watchtower -once -state /tmp/watchtower-state.json

# 指定注册表与 platoon，每 10s 巡检，连续 3 次失败才重派
WATCHTOWER_REGISTRY=./docs/integration-registry.md \
PLATOON_TOKEN=secret \
go run ./cmd/watchtower \
  -registry ./docs/integration-registry.md \
  -interval 10s \
  -fail-threshold 3 \
  -platoon-url http://127.0.0.1:8080 \
  -state /tmp/watchtower-state.json
```
