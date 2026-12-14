# Integration Registry（本地演示样例）

正式数据源由 platoon 维护：`platoon/docs/integration-registry.md`。
watchtower-go 通过 `-registry` 或 `WATCHTOWER_REGISTRY` 指向该文件；本文件是离线演示样例。

| service | base_url | health | metrics | trace |
|---|---|---|---|---|
| platoon | http://127.0.0.1:8080 | /healthz | /metrics | /debug/trace |
| tracekit | http://127.0.0.1:9000 | /healthz | /metrics | /debug/trace |
| nexus-ui | http://127.0.0.1:8090 | /healthz | /metrics | /debug/trace |
