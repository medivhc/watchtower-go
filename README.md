# watchtower-go
**全网自动更新器（Go）。** 检测各节点二进制版本（nexus/easytier/舰队项目），灰度滚动升级+健康检查+自动回滚——把"全网升 X.Y.Z"变成一条命令。

## I4 巡检闭环（分支 `i4-loop`）

```bash
go run ./cmd/watchtower \
  -registry ../platoon/docs/integration-registry.md \
  -platoon-url http://127.0.0.1:8080 \
  -state /tmp/watchtower-state.json \
  -interval 30s -fail-threshold 2
```

- 按 registry 逐个探测 `/healthz`，默认连续 2 次失败判定异常
- 异常时 POST platoon `/api/redispatch`，工作包 `watchtower:<service>`
- 每轮结果与重派结果原子写回 `-state` JSON，并输出单行 JSON 事件
- `-once` 跑一轮即退出，便于端到端演示；`-listen :7431` 可额外暴露自身 `/healthz`、`/metrics`

测试包含端到端用例：注入一个 500 故障 → 连续失败达到阈值 → 假 platoon 收到重派 → 状态文件记录 `redispatched:true`。
