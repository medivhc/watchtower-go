# watchtower-go
**全网自动更新器（Go）。** 检测各节点二进制版本（nexus/easytier/舰队项目），灰度滚动升级+健康检查+自动回滚——把"全网升 X.Y.Z"变成一条命令。

## I4 巡检闭环（分支 `i4-loop`）

```bash
# 只跑一轮，便于演示/验收
go run ./cmd/watchtower \
  -registry docs/integration-registry.md \
  -platoon-url http://127.0.0.1:8080 \
  -state /tmp/watchtower-state.json \
  -interval 30s -fail-threshold 2 -once
```

- 注册表读取 Markdown 中 `yaml` / `yml` 围栏里的 `services` 列表，字段：`name/base_url/health/metrics/trace`
- 逐个 GET health（仅 200 算成功），连续 `-fail-threshold` 次失败判定异常
- 异常时 POST platoon `/api/redispatch`，工作包 `watchtower:<service>`，带 `PLATOON_TOKEN` 时加 Bearer
- 每轮结果与重派结果原子写回 `-state` JSON，同时 stdout 输出 `kind=probe|redispatch` 的 JSON 行
- 恢复后失败计数清零；同一次故障只重派一次，避免重派风暴

详见 [`docs/integration-registry.md`](docs/integration-registry.md)。
