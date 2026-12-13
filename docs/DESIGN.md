# watchtower-go 总体设计（W-01）

> 状态：W-01 设计评审稿，待协调者验收。
> 日期：2026-12-13。
> 对应 issue：[medivhc/watchtower-go#1](https://github.com/medivhc/watchtower-go/issues/1)（W-01 设计评审）。
> 依据：[`docs/coordinator/00-overview.md`](coordinator/00-overview.md) 与 [README](../README.md)。
>
> 本文是阶段 0 的设计基线。W-02 骨架、W-10～W-15 实现以本文的模块边界、接口草案、
> 存储 schema 与不变量为准；实现若偏离本文，必须在同一个 PR 内说明理由并回写本文。
> 本文不是对外契约；对外 CLI/HTTP 行为以本文的接口章节和各工作项验收为准。

术语约定：

- **版本目录（catalog）**：一份**已签名**的版本清单，描述“哪个组件、哪个版本、
  哪个平台、从哪个 URL 下载、SHA-256 是多少”，是所有升级动作的唯一版本来源。
- **升级剧本（playbook）**：声明式 YAML，描述“升什么、升哪些节点、分几批、
  怎么判健康、失败怎么办”（D1）。
- **回滚判据（rollback criteria）**：健康检查连续 N 次失败即触发回滚（D2），
  并补充批次/全局中止阈值与“不可达不算业务失败”的边界。
- **管理端（control plane）**：`watchtower serve` 所在节点、`role=control-plane`
  的节点、以及版本目录中标记 `protected: true` 的组件（默认含 nexus 控制面与
  watchtower 自身）。管理端**永不进入自动批次**（D3）。

---

## 0. 结论摘要

1. **形态**：单二进制 `watchtower`，三种角色子命令——`serve`（编排器 + 状态看板）、
   `agent`（节点侧执行器）、`ctl` 系列（`catalog/playbook/rollout/node`，HTTP 客户端）。
   `serve` 是唯一写 SQLite 的进程；`agent` 只写本机 journal 与备份，不碰控制库。
2. **推送式执行，不做 MVP 常驻 agent 守护进程**：编排器通过 **nexus exec** 在目标节点
   执行 `watchtower agent apply`，计划（plan）由 stdin 传入，agent 以**单行 JSON + 退出码**
   回报。理由：W-13 已明确 nexus exec 集成；避免“升级 agent 自己”的自举问题；
   agent 无入站端口，攻击面小。拉模式（agent 长轮询）作为 V2 `Transport` 扩展点。
3. **版本目录 = JSON + Ed25519 分离签名 + 单调 `sequence` + 过期时间**。JSON 由 CI
   生成、机器读取（stdlib 即可）；剧本是人类手写，才用 YAML（D1）。签名覆盖
   **清单原始字节**，不做 JCS 规范化，避免“验签的字节 ≠ 分发的字节”。
4. **不信任 URL，只信任哈希**：制品 SHA-256 与大小来自已签名清单；agent 下载后先验
   哈希再落盘替换；解包只允许清单声明的 `entrypoint`，拒绝路径穿越、绝对路径、
   符号链接与设备文件。
5. **原子替换 + 备份 + 可回滚**：每个节点每次操作前把“旧二进制 + 服务定义 + 配置快照”
   备份到本机目录；替换用同目录 `rename`；Windows 因运行中 exe 不可覆盖，采用
   `stop → 旧改名为 .old → 新改名为正式名 → start`，失败原路改回。备份保留最近 2 份。
6. **灰度 = 金丝雀 + 反亲和分波 + 有界并发**：首批默认 1 台并静置观察（soak），
   后续按 `batchSize` 分波，同一子批尽量落在不同 `zone`；排序由
   `hash(rollout_id, node_id)` 决定，保证可复现。全流程有 `maxUnavailable` 与单节点互斥锁。
7. **回滚判据（D2）落地**：健康检查**连续 `failureThreshold`（默认 3）次失败** → 该节点
   自动回滚；金丝雀失败 → 整个 rollout 中止；后续批次失败数超过阈值 → 中止当前批次
   并回滚本批次；**控制通道不可达属于基础设施故障 → 暂停而非回滚**（回滚命令也发不出去）。
   回滚自身失败 → 立即暂停 + 隔离节点 + 告警，等待人工。默认**不自动回滚已成功的旧批次**
   （避免放大爆炸半径），全量回滚是显式命令或 `rollback.scope: fleet` 显式开启。
8. **管理端保护（D3）三层防线**：剧本校验期拒绝 → 运行时创建 `node_ops` 前二次校验 →
   人工审批记录（`approvals` 表，actor + reason）。`watchtower` 自身、`role=control-plane`
   节点、catalog 中 `protected:true` 的组件均受保护；`confirmProtected: true` 只表示
   “允许提交审批”，rollout 仍强制停在 `pending`，必须再显式 `approve` 才会运行。
9. **状态机全部落库，先写后做**：rollout / batch / node_op / step 四级状态，
   每一步开始前先持久化，崩溃后按 `node_op` + agent 本地 journal 对账续跑；
   同一组件同时最多一个活跃 rollout（SQLite 部分唯一索引 + `BEGIN IMMEDIATE` 保证）。
10. **存储**：`modernc.org/sqlite`（纯 Go，`CGO_ENABLED=0` 可交叉编译），WAL，
    迁移前 `VACUUM INTO` 备份，迁移只前进不回退。只新增两个第三方依赖：
    `modernc.org/sqlite`、`gopkg.in/yaml.v3`。
11. **可观测**：`slog` JSON 日志 + `/metrics` 文本指标 + SSE 事件流 + `go:embed`
    单页看板（无前端构建链）。所有变更写 `audit_log`。
12. **测试与 CI 三平台**：Linux/amd64 跑完整单测 + `-race` + 集成 + e2e 升级演练；
    Windows/amd64 原生 `build/vet/test -short`（含 PowerShell 转义与 SCM 路径）；
    Android/arm64 交叉编译 + 测试二进制编译检查（运行时限定 Termux）。
    详见 §14。
13. **D1 维持，D2 维持并细化，D3 维持并强化**：见 §15。

---

## 1. 目标、非目标与威胁模型

### 1.1 目标

- 把“全网升 X.Y.Z”变成一条命令：选组件 → 选版本（来自签名目录）→ 选剧本 →
  金丝雀 → 分波推进 → 健康验证 → 失败自动回滚。
- 节点侧动作可审计、可重放、可幂等：下载、校验、备份、替换、重启、健康、回滚。
- 多平台节点统一编排：Linux（systemd / procd 预留）、Windows（SCM）、
  Android（Termux `termux-services`）。
- 升级过程可暂停、可中止、可人工接管；编排器崩溃后能对账续跑，不重复升级。
- 版本来源可信：离线签名、防重放、防降级、防篡改、可离线镜像。
- 单机可部署、可交叉编译、无 broker / 无容器运行时 / 无外部数据库。

### 1.2 非目标（MVP）

- **不做** 通用配置管理（Ansible/Puppet 替代品）、任意脚本分发、任意命令执行平台。
- **不做** 组件自身的构建/打包；watchtower 只消费 CI 产出的制品与清单。
- **不做** 多编排器高可用 / Raft / 分布式锁；MVP 单活 `serve`。
- **不做** 自动升级管理端（D3）；不做 watchtower 自升级的自动化（有手工 runbook）。
- **不做** 数据库/有状态服务的数据迁移；只处理“二进制 + 服务定义 + 配置快照”的替换。
- **不做** 跨大版本的业务兼容判断；`min_from` 只做版本门槛，不替代组件自身的迁移说明。
- **不做** 公网暴露；默认只监听 loopback，跨节点走 nexus `.internal`（D2 沿用舰队约定）。
- **不做** Android 普通 App 内的运行时升级；`android/arm64` 运行时只支持 Termux，
  普通 App 仅作为编译目标。
- **不做** 断点续传/多源 CDN 调度（V2）；MVP 支持 HTTP(S) 与 `file://` 镜像。

### 1.3 角色、信任边界与攻击面

```
       人 / CI / 定时任务
             │  CLI（HTTP + Bearer）
             ▼
┌───────────────────────────────────────────┐
│ watchtower serve（编排器，单活）           │
│  - catalog 缓存与验签                      │
│  - playbook 校验 → plan → batch            │
│  - 健康检查 / 回滚决策 / 状态机            │
│  - SQLite（控制库，0600）                  │
│  - HTTP API + SSE + 看板                   │
└───────────────┬───────────────────────────┘
                │ nexus exec（控制通道）
                │ argv + stdin(plan) → stdout(JSON)
                ▼
┌───────────────────────────────────────────┐
│ 节点 N：watchtower agent（短进程）         │
│  - 下载/校验/备份/替换/重启/回滚           │
│  - 本地 journal（可对账）                  │
│  - 服务管理器：systemd / SCM / termux      │
│  - 受管组件：nexus / easytier / 舰队项目   │
└───────────────────────────────────────────┘
                │ 健康探测（HTTP/TCP/exec/version）
                └──────────────► 节点上的服务
```

**要防的：**

- 伪造/篡改版本目录，诱导全网安装恶意二进制 → Ed25519 验签 + SHA-256 + 防重放。
- 目录回滚攻击（拿旧清单重放）→ 单调 `sequence` + 过期时间 + 本地已见最大值。
- 降级攻击（把节点降到有漏洞的旧版本）→ 默认拒绝低于当前版本，需审批 + 显式参数。
- 剧本越权（误把管理端纳入批次）→ 校验期 + 运行时双重拒绝 + 审批记录。
- 命令注入 / 参数注入（节点名、版本号、路径进入 shell）→ 全程 argv，禁止拼接；
  nexus exec 适配层对 Windows/Unix 做**表驱动测试**的转义；节点地址白名单字符集。
- 制品路径穿越 / zip-slip / 符号链接覆盖 → 只解出 `entrypoint`，目标路径必须在
  `allowed_roots` 内，拒绝绝对路径与 `..`。
- 半升级状态（替换后未重启就崩溃）→ 先写 journal、先备份、可重入；启动时对账。
- 恶意/错误节点返回超大输出或永远不退出 → 输出上限 64 KiB、硬超时、进程组 kill。
- 编排器崩溃后重复执行 → `node_op` 幂等键 + agent journal 去重（plan SHA 冲突即拒绝）。

**MVP 不承诺防的：**

- 已经拿到编排器主机 root / 同 UID 代码执行权的攻击者。
- 已经拿到节点 root 的攻击者（agent 以高权限运行，属于受信执行者）。
- nexus 覆盖网络本身被攻破；watchtower 依赖 nexus 的链路信任。
- 供应链上游（构建机、签名私钥保管）被攻破；只能通过密钥轮换与审计缓解。
- 组件升级后的业务正确性；健康检查只证明“服务活着且版本对”，不证明业务无回归。

### 1.4 部署形态与数据目录

| 角色 | 默认监听/位置 | 数据目录 | 权限 |
|---|---|---|---|
| `serve`（Linux） | `127.0.0.1:7431` | `/var/lib/watchtower/`（`watchtower.db`、`catalog/`、`logs/`） | 目录 `0700`，DB `0600` |
| `serve`（Windows） | `127.0.0.1:7431` | `%ProgramData%\watchtower\` | 仅 Administrators/SYSTEM |
| `agent`（Linux） | 无监听 | `/var/lib/watchtower-agent/`（`journal/`、`backups/`） | root，`0700` |
| `agent`（Windows） | 无监听 | `%ProgramData%\watchtower-agent\` | SYSTEM/Administrators |
| `agent`（Termux） | 无监听 | `$PREFIX/var/lib/watchtower-agent/` | 当前用户，`0700` |

- `serve` 与 `agent` 可以是同一台机器，也可以是不同机器；D3 保护的是“管理端节点”，
  不是“装了 serve 的进程”。
- 生产建议 `serve` 用 systemd/Windows 服务守护；`agent` 由 nexus exec 按需拉起，
  不需要常驻。
- 配置文件为 JSON（stdlib 解析）；剧本为 YAML（D1）。配置示例见 §3.4。

---

## 2. 总体架构

### 2.1 运行形态

单二进制、多子命令：

```
watchtower serve     # 编排器：API + 看板 + 调度 + 健康 + 回滚
watchtower agent     # 节点侧：apply / rollback / status / version / doctor
watchtower catalog   # fetch / verify / show / diff（读 serve 缓存或本地文件）
watchtower playbook  # validate / plan / explain（离线可用，不写库）
watchtower rollout   # start / list / show / pause / resume / abort / rollback
watchtower node      # list / add / remove / drain / undrain
watchtower version | doctor
```

- `rollout/node/catalog` 默认通过 HTTP 调用 `serve`，避免第二个进程直接写控制库。
- `playbook validate/plan` 是纯函数，可在 CI 里对剧本做静态校验（不需要 serve）。
- `agent` 不读配置文件里的目录清单；它只接受**编排器下发的 plan**，并做本地边界校验
  （`allowed_roots`、`node_id` 绑定、`plan_sha256`）。

### 2.2 包布局

```
cmd/watchtower/            main；子命令注册
internal/cli/              serve/agent/ctl 的参数解析与装配
internal/config/           JSON 配置、默认值、校验
internal/catalog/          清单类型、验签、选择、缓存
internal/spec/             共享规格类型（Duration/Health/Check/Rollback）
internal/playbook/         YAML 解析、校验、归一化
internal/plan/             plan 类型、确定性序列化、哈希
internal/inventory/        节点与已装组件快照（只读视图 + 状态更新）
internal/executor/         nexus exec 适配 + local 适配（测试/单机）
internal/health/           检查实现、连续失败状态机
internal/orchestrator/     rollout 引擎、批次规划、回滚决策、对账
internal/store/            SQLite 迁移、事务、查询
internal/api/              HTTP JSON + SSE
internal/dashboard/        go:embed 单页 HTML/JS
internal/agent/            apply 流水线、journal、幂等
internal/backup/           备份创建/恢复/清理
internal/platform/         systemd/SCM/termux/procd 适配（build tags）
internal/version/          semver 解析与比较
internal/clock/            可注入时钟（测试）
internal/obs/              slog、metrics、audit
internal/testutil/         假时钟、假节点、临时库、制品工厂
```

依赖方向单向：`cli → api/orchestrator → store/health/executor → catalog/playbook/plan`；
`agent → backup/platform/version`。`store` 不依赖 `orchestrator`，`agent` 不依赖 `store`
（节点侧没有控制库）。`playbook` 与 `plan` 都只依赖 `internal/spec`（共享 Duration/
Health/Check/Rollback 类型放 `spec`，避免 `playbook ⇄ plan` 循环依赖）。

### 2.3 进程内并发模型

- **单写者**：只有 `serve` 写 SQLite；所有状态迁移用 `BEGIN IMMEDIATE` 短事务。
- **调度循环**：`RolloutRunner` 一个 goroutine 负责挑选可推进的 rollout；每个 rollout
  内部用 `maxUnavailable` 大小的 worker 池并发处理节点；每个节点一把互斥锁（内存
  `sync.Map[nodeID]*sync.Mutex` + DB `node_ops` 唯一约束双保险）。
- **健康循环**：独立 goroutine，按 `interval` 采样；结果先落 `health_checks`，
  再驱动状态机；不阻塞调度。
- **SSE**：从 `node_events` 表按 `seq` 游标推送（`Last-Event-ID` 重放），进程内用
  `sync.Cond` 唤醒，不额外引入消息总线。
- **优雅退出**：SIGINT/SIGTERM → 停止接受新 rollout → 等在途节点操作到安全点
  （替换/重启不可中断，最多等 `agent.timeout`）→ 写 `state=paused` → 退出。
  下次启动进入对账（§6.6）。

### 2.4 一次发布的时序

```
人/CI: watchtower rollout start -f playbook.yaml --yes
  │
  ├─ serve: 拉取/验签 catalog（或使用缓存，记录 manifest_id + sha256）
  ├─ serve: 解析 playbook → 展开 selector → 生成 Plan（批次、节点、制品）
  ├─ serve: 校验（保护节点、版本门槛、当前版本、并发、审批）
  ├─ DB:    INSERT rollouts + rollout_batches + node_ops（一个事务）
  │
  ├─ batch 0（canary）：对每个节点
  │    ├─ Exec(agent status)  ← 可选，对账
  │    ├─ Exec(agent apply, stdin=NodePlan) → JSON
  │    ├─ 健康采样：连续 successThreshold 次成功 → healthy
  │    └─ 连续 failureThreshold 次失败 → Exec(agent rollback) → rolled_back
  ├─ canary soak 通过 → batch 1..N（同样的节点流水线，受 maxUnavailable 限制）
  │
  └─ 全部成功 → rollout.succeeded；任一触发中止 → abort/rollback → 记录原因
```

---

## 3. 版本目录（catalog，W-10）

### 3.1 格式：JSON（机器生成、机器读取）

`catalog-<channel>.json`（UTF-8，无 BOM，末尾单个 `\n`）示例：

```json
{
  "schema_version": 1,
  "channel": "stable",
  "sequence": 42,
  "issued_at": "2026-12-13T00:00:00Z",
  "expires_at": "2027-01-12T00:00:00Z",
  "key_id": "prod-2026",
  "components": [
    {
      "name": "nexus",
      "protected": true,
      "versions": [
        {
          "version": "1.9.3",
          "min_from": ["1.8.0"],
          "min_agent_version": "0.4.0",
          "notes": "修复 exec 通道重连抖动",
          "artifacts": [
            {
              "os": "linux",
              "arch": "amd64",
              "format": "raw",
              "url": "https://artifacts.example.com/nexus/1.9.3/nexus_linux_amd64",
              "sha256": "aae2a19ee34e1319bba0f6898c2b103521020df2de2ef020fe8bf7ab08826508",
              "size_bytes": 18874368,
              "entrypoint": "nexus"
            },
            {
              "os": "windows",
              "arch": "amd64",
              "format": "zip",
              "url": "https://artifacts.example.com/nexus/1.9.3/nexus_windows_amd64.zip",
              "sha256": "1663e3137cc49879e12bfea1015459c25eebd87ff3dcf3c2a9dc2f0882f50a7b",
              "size_bytes": 20123648,
              "entrypoint": "nexus.exe"
            }
          ]
        }
      ]
    }
  ]
}
```

字段约束：

| 字段 | 约束 |
|---|---|
| `schema_version` | 目前只接受 `1`；未知版本拒绝（前向不兼容必须显式升级 watchtower） |
| `channel` | `stable` / `beta` / `canary` / 自定义；与文件名、配置一致 |
| `sequence` | 每个 channel 单调递增；用于防重放 |
| `issued_at` / `expires_at` | RFC 3339 UTC；`expires_at > issued_at`；默认有效期 90 天 |
| `key_id` | 必须在 `trusted_keys` 中；支持多把并存以轮换 |
| `component.name` | `^[a-z0-9][a-z0-9._-]{0,63}$` |
| `component.protected` | `true` 表示管理端组件，自动批次永不包含（D3） |
| `version` | 严格 semver 2.0（可带 `v` 前缀，入库去前缀）；不支持“日期版本” |
| `min_from` | 可选；当前版本必须 ≥ 其中任一（用于阻断跨大版本直升） |
| `min_agent_version` | 可选；agent 版本不足时返回 `E_AGENT_TOO_OLD`，不进入替换 |
| `artifacts[].os/arch` | `GOOS/GOARCH` 风格：`linux/amd64`、`windows/amd64`、`android/arm64` |
| `format` | `raw` / `tar.gz` / `zip`；未知格式拒绝 |
| `url` | `https://` 或 `file://`；不允许 `http://`（除非配置显式允许内网明文） |
| `sha256` | 64 位小写 hex；必填（正文示例使用完整哈希；`backup_id` 里的短后缀只是目录标识，不是哈希） |
| `size_bytes` | 必须 > 0；下载后先比大小再比哈希 |
| `entrypoint` | 包内相对路径；`raw` 可省略（整个文件即制品） |

**裁决**：catalog 用 JSON 而不是 YAML——它是 CI 产物，需要稳定的字节级签名与
stdlib 解析；YAML 的隐式类型/锚点会让“签名字节”和“解析结果”产生歧义。D1 要求
YAML 的是**剧本**，不是目录。

### 3.2 签名、信任与防重放

签名文件 `catalog-<channel>.json.sig`：base64（单行）编码的 64 字节 Ed25519 签名，
**直接对 `catalog-*.json` 的原始字节签名**。

验证流程（`catalog.Verify`）：

1. 读取清单原始字节 `raw` 与签名 `sig`；`len(sig)==64`。
2. 用 `key_id` 在 `trusted_keys` 中找到公钥；未知 `key_id` → `E_CATALOG_UNKNOWN_KEY`。
3. `ed25519.Verify(pub, raw, sig)` 失败 → `E_CATALOG_BAD_SIGNATURE`。
4. 解析 JSON（`DisallowUnknownFields`），校验 §3.1 全部约束。
5. 时间检查：`now > expires_at + clock_skew` → `E_CATALOG_EXPIRED`；
   `issued_at > now + clock_skew` → `E_CATALOG_NOT_YET_VALID`。
6. 防重放：`sequence` 必须 **大于** 本地该 channel 已见最大值；相等且 `sha256`
   相同视为幂等刷新，否则 `E_CATALOG_REPLAY`。
7. 通过后在一个事务内：写 `catalog_manifests`（含 `raw`、`sha256`、`key_id`）、
   `catalog_versions`、`catalog_artifacts`，并 **upsert `components`**
   （`protected` 取 catalog 与 inventory 的 OR），最后更新本地最大 `sequence`。

关键裁决：

- **不做 JCS/规范化**。签名对象就是分发的字节；任何中间层（CDN、代理、编辑器）
  改动一个空格都会验签失败——这是期望行为。
- **私钥不落在 `serve` 上**。签名在 CI/离线签名机完成；`serve` 只有公钥。
  密钥轮换：新 `key_id` 提前加入 `trusted_keys`，旧 key 保留一个发布周期后移除。
- **离线/演练**：配置 `catalog.allow_file_source: true` 时允许 `file://`；e2e 用
  测试密钥现场生成清单，不依赖网络。
- **降级**：`rollout start --allow-downgrade` 且必须带 `--reason` 并写 `approvals`；
  自动批次永远不允许降级。

### 3.3 版本选择

- 剧本写死 `target.version`，或写 `target.channel` + `target.version: latest`。
  **裁决**：生产剧本推荐写死版本，`latest` 只用于开发；无论哪种，rollout 创建时
  都把解析结果固化到 `rollouts.to_version` + `manifest_id` + `manifest_sha256`，
  之后目录再变也不影响本次发布。
- 每台节点按 `os/arch` 选制品；**没有精确匹配就失败**，不做“android 回退到 linux”
  之类的隐式回退（不同 libc/SELinux 语义不同）。
- 已装版本 == 目标版本：节点标记 `skipped`，不计入失败；全部节点都 skipped 时
  rollout 直接 `succeeded`（并记录原因 `no-op`）。

### 3.4 配置（`serve`）

```json
{
  "listen": "127.0.0.1:7431",
  "data_dir": "/var/lib/watchtower",
  "token_file": "/etc/watchtower/token",
  "serve_node_id": "n-hk-00",
  "catalog": {
    "sources": [
      {
        "channel": "stable",
        "url": "https://artifacts.example.com/catalog-stable.json",
        "sig_url": "https://artifacts.example.com/catalog-stable.json.sig"
      }
    ],
    "trusted_keys": [
      { "id": "prod-2026", "public_key": "base64:AbCd...==" }
    ],
    "max_age": "24h",
    "clock_skew": "5m",
    "allow_file_source": false,
    "allow_http": false
  },
  "inventory": "/etc/watchtower/nodes.json",
  "executor": {
    "type": "nexus",
    "nexus_bin": "/usr/local/bin/nexus",
    "timeout": "10m",
    "max_output_bytes": 65536
  },
  "rollout": {
    "max_concurrent_nodes": 8,
    "default_verify_timeout": "5m",
    "health_retention_days": 30
  }
}
```

`nodes.json`（节点清单，MVP 手工维护，V2 可换 `Discovery` 实现）：

```json
{
  "nodes": [
    {
      "id": "n-hk-01",
      "name": "hk-edge-01",
      "addr": "hk-edge-01.internal",
      "os": "linux",
      "arch": "amd64",
      "role": "worker",
      "groups": ["edge", "asia"],
      "labels": { "zone": "hk-a" },
      "agent_version": "0.4.0",
      "components": [
        {
          "name": "nexus",
          "version": "1.9.2",
          "path": "/usr/local/bin/nexus",
          "service": "nexus.service",
          "manager": "systemd"
        }
      ]
    }
  ]
}
```

- `role=control-plane` 或 `labels.protected=true` → 节点受 D3 保护。
- `manager`：`systemd` / `windows` / `termux` / `procd`；MVP 实现前三者，`procd` 预留。
- 清单变更走 `watchtower node add/remove` 写回文件并写审计；不做自动发现（V2）。

---

## 4. 升级剧本（playbook，D1）

### 4.1 完整示例

```yaml
apiVersion: watchtower/v1
kind: UpgradePlaybook
metadata:
  name: nexus-stable-1.9.3
  description: nexus 1.9.3 全网灰度
spec:
  component: nexus
  target:
    channel: stable
    version: "1.9.3"          # 写死版本；"latest" 仅开发用

  selectors:
    groups: [edge]             # 空 = 全部 worker
    labels: { tier: edge }
    exclude: [control-plane]   # 显式排除；protected 节点无论如何都会被剔除

  strategy:
    type: rolling              # MVP 仅 rolling
    canary:
      count: 1                 # 首批 1 台
      soak: 10m                # 金丝雀健康后静置观察
    batchSize: 3
    maxUnavailable: 1
    interval: 30s              # 波次间隔
    antiAffinity: zone         # 同一子批尽量不同 zone；none 表示不约束

  health:
    initialDelay: 20s          # 重启后等待
    interval: 5s
    timeout: 3s
    successThreshold: 2        # 连续 2 次成功才算健康
    failureThreshold: 3        # D2：连续 3 次失败触发回滚
    verifyTimeout: 5m          # 超时未达健康也触发回滚（覆盖抖动）
    checks:
      - name: http-health
        type: http
        url: "http://127.0.0.1:8080/healthz"
        expectStatus: 200
      - name: process
        type: exec
        argv: ["systemctl", "is-active", "nexus"]
        expectExit: 0
      - name: version
        type: version            # agent 读取二进制/服务上报的版本
        expect: "1.9.3"

  rollback:
    automatic: true
    scope: batch               # batch（默认）| fleet
    maxAttempts: 1
    keepBackups: 2

  gates:
    manualApproval: false      # true 时启动后暂停，等人工 approve
    confirmProtected: false    # D3：true 也只是“允许提交审批”，不是放行

  timeouts:
    perNode: 10m
    total: 2h
```

### 4.2 语义

- **selector 展开是确定性的**：`groups` 取交集、`labels` 全匹配、`exclude` 是
  group/label/node-id 的并集；随后剔除 `offline`、`draining`、`quarantined`、
  `protected`、以及缺少该组件的节点。展开结果按 `hash(rollout_id + node_id)` 排序，
  同一次 plan 重跑结果一致。
- **批次**：canary 单独一批（`batch 0`），其余按 `batchSize` 切分；`antiAffinity: zone`
  在切分时做贪心重排，使同一批尽量覆盖不同 zone（不是硬约束，节点不够时允许重复，
  但要在 plan 里标注 `affinityRelaxed=true`）。
- **`maxUnavailable`** 限制“同一时刻处于替换/重启/验证中”的节点数；canary 阶段恒为 1。
- **`gates.manualApproval`**：创建后 state=`pending`，必须
  `watchtower rollout approve <id>`（带 actor/reason）才进入 running。
- **`rollback.scope`**：`batch` 只回滚当前批次与失败节点；`fleet` 会按相反顺序回滚
  本次 rollout 升级过的**所有**节点。默认 `batch`，理由见 §6.5。
- **时间**：所有 duration 是 Go duration 字符串；`perNode` 是 agent 单节点操作总预算，
  `total` 是整个 rollout 的墙钟上限，超时按“中止 + 回滚当前批次”处理。

### 4.3 校验规则（`playbook.Validate`）

按顺序执行，任一失败返回 `E_PLAYBOOK_*` 与可读的字段路径：

1. `apiVersion == watchtower/v1`、`kind == UpgradePlaybook`。
2. 必填：`metadata.name`、`spec.component`、`spec.target`、`spec.strategy`、
   `spec.health.checks` 至少 1 项。
3. `strategy.type == rolling`；`batchSize >= 1`；`maxUnavailable >= 1`；
   `canary.count >= 1`；`canary.soak >= 0`。
4. `health.failureThreshold` 在 `1..20`；`successThreshold >= 1`；
   `interval >= 1s`、`timeout >= 1s`；`timeout > interval` 时返回告警
   （引擎会跳过与上一次探测重叠的 tick，不会并发探测）。
5. check 类型白名单：`http`（需 `url` + `expectStatus`）、`tcp`（`address`）、
   `exec`（`argv` 非空，`argv[0]` 必须在 **exec 白名单**：`systemctl`、`sc.exe`、
   `sv`、`/usr/local/bin/watchtower`）、`version`（`expect` 为 semver）。
   **不允许 shell 字符串**，`argv` 逐项执行。
6. `rollback.scope ∈ {batch, fleet}`；`rollback.keepBackups >= 1`。
7. 目标版本必须存在于 catalog，且该组件有匹配所有选中节点 `os/arch` 的制品；
   缺失则报“哪些节点缺制品”，不静默跳过。
8. 保护检查：若展开结果包含受保护节点/组件，且 `gates.confirmProtected != true`
   → `E_PROTECTED_TARGET`。若为 true，创建请求必须同时携带
   `confirm.protected=true` 与 `reason`（≥8 字符）；服务端在同一事务内写
   `approvals(scope=protected)`，并把 rollout 置为 `pending`，**必须再显式
   `approve` 才能运行**（两条独立的人工动作，D3）。
9. 版本门槛：所有节点当前版本必须满足目标版本的 `min_from`（若有）；
   否则 `E_VERSION_GATE`，列出不满足的节点。
10. 同一组件已有活跃 rollout → `E_ROLLOUT_CONFLICT`。
11. 通过后编译为 `Plan`，对规范化 JSON 求 SHA-256 作为 `plan_sha256`，写入
    `rollouts.plan_json/sha256`。**执行期间不再重新解释 YAML**，避免 TOCTOU。

### 4.4 裁决：不做通用 DSL、不做脚本

- 剧本只描述“批次 + 健康 + 回滚 + 门禁”，不提供变量、条件、循环、模板。
  需要复杂逻辑时，用**多个剧本**或组件自身的发布说明，不在 watchtower 里写图灵完备 DSL。
- 健康检查的 `exec` 不是“任意命令执行”：`argv` 白名单 + 每项长度上限 + 禁止 shell
  元字符（白名单命令本身固定），并且只在节点本地由 agent 执行。
- 剧本进库保存**原文 + plan 规范化 JSON + sha256**，保证“当时到底跑了什么”可审计。

---

## 5. 节点 agent（W-11）

### 5.1 输入：NodePlan

编排器把 `NodePlan` 以 JSON 写到 agent 的 stdin（`--plan -`），并附
`--plan-sha256 <hex>` 绑定内容；stdin 不可用的传输适配器可退化为
`--plan-file <path>`（由同一 exec 适配器分两步安全落盘）。上限 256 KiB。

```json
{
  "schema_version": 1,
  "op_id": "op-7f3c...",
  "rollout_id": "ro-2a91...",
  "node_id": "n-hk-01",
  "component": "nexus",
  "action": "upgrade",
  "from_version": "1.9.2",
  "to_version": "1.9.3",
  "artifact": {
    "os": "linux", "arch": "amd64", "format": "raw",
    "url": "https://artifacts.example.com/nexus/1.9.3/nexus_linux_amd64",
    "sha256": "aae2a19ee34e1319bba0f6898c2b103521020df2de2ef020fe8bf7ab08826508",
    "size_bytes": 18874368, "entrypoint": "nexus"
  },
  "install": {
    "path": "/usr/local/bin/nexus",
    "service": "nexus.service",
    "manager": "systemd",
    "version_argv": ["/usr/local/bin/nexus", "version", "--json"]
  },
  "backup": {
    "dir": "/var/lib/watchtower-agent/backups",
    "keep": 2,
    "include": ["/etc/nexus/config.yaml"]
  },
  "health": { "initial_delay": "20s", "timeout": "5m" },
  "limits": { "downloadBytes": 268435456, "allowedRoots": ["/usr/local/bin", "/opt", "/etc/nexus"] }
}
```

agent 的本地校验：`plan_sha256` 匹配、`node_id` 等于本机标识（配置或主机名）、
`install.path` 在 `allowedRoots` 内、`artifact.url` scheme 合法、`to_version` 是 semver、
`version_argv[0]` 等于 `install.path`（防止借版本探测执行任意程序）、
`component/version` 字符集合法。任一失败 → `E_PLAN_INVALID`，不下载、不落盘。

plan 里的 `action` 取 `upgrade` / `repair` / `rollback`；`rollback` 时必须带
`backup_id` 且忽略 `artifact`（版本以备份元数据为准）。`health` 只给 agent 自己用：
`initialDelay` 后等待服务就绪，`timeout` 是“等到可执行版本探测”的上限；
**连续失败判据与回滚决策在编排器侧**（§6.3），
agent 不做长驻健康判断，避免“谁说了算”不明确。

### 5.2 流水线（每步幂等、逐步记 journal）

```
precheck → download → verify → backup → stage → replace → restart → verify-version
   │           │         │        │        │        │         │            │
   └─ 失败即停，按已完成的步骤决定是否需要 rollback（backup 之后失败必回滚）
```

1. **precheck**：磁盘空间 ≥ 制品大小 × 2；目标路径存在且可写；服务管理器可用；
   当前版本 == `from_version`（否则 `E_VERSION_DRIFT`，除非 `action=repair`）。
2. **download**：下载到 `<install.path>.new-<op_id>` 同目录临时文件（保证同文件系统
   rename）；流式写 + `io.LimitReader(size+1)`；边写边算 SHA-256；失败删除临时文件。
3. **verify**：大小 == `size_bytes` 且 SHA-256 == 清单值；包格式检查；解包时只允许
   `entrypoint` 一个条目，校验 `filepath.Clean` 后仍在解包根内、拒绝符号链接/硬链接/
   设备文件/绝对路径；产物权限 `0755`（Windows 不加执行位）。
4. **backup**：备份旧二进制 + 服务定义（systemd unit / 计划任务或 SCM 配置 /
   termux 脚本）+ `backup.include` 中的配置文件；写 `backup.json`（版本、sha256、
   文件列表、时间）；目录 `<backup.dir>/<component>/<version>-<UTC>-<rand4>/`。
   备份失败 → 整个操作失败，**不进入替换**。
5. **stage**：把验证过的产物放到 `install.path + ".new"`，权限/属主正确；
   如果目标在只读分区/需要提权，直接失败并给出可操作错误。
6. **replace**：
   - Linux/Termux：`stop service` → `rename(target, target+".old-"+op)` →
     `rename(new, target)` → `start service`。rename 失败则原路改回。
   - Windows：`sc.exe stop` → 轮询 `STOPPED`（≤30s）→ 旧 exe 改名为 `.old-<op>`
     → 新 exe 改名为正式名（失败重试 3 次，退避 200ms/500ms/1s，规避 AV 扫描锁）
     → `sc.exe start`。
7. **restart**：调用服务管理器 start/restart，轮询运行状态；记录 PID/启动时间。
8. **verify-version**：用 plan 的 `install.version_argv` 读取实际版本（默认
   `<install.path> version --json`，解析 `version` 字段；必要时回退到服务 `/version`
   端点），必须等于 `to_version`；否则 `E_VERSION_MISMATCH` → 回滚。
9. **清理**：成功后删除临时文件与 `.old-*`；按 `keep` 清理旧备份（保留最新 N 份 +
   当前回滚所需的那份）。

**回滚**（`watchtower agent rollback --plan -`）：停服务 → 从备份恢复二进制/服务定义/
配置 → 校验 sha256 → 启动 → 验证版本 == `from_version` → 健康探测（最多 `health.timeout`）。
失败 → `E_ROLLBACK_FAILED`，保留备份与 journal，不再重试（由编排器隔离节点）。

### 5.3 平台差异

| 事项 | Linux | Windows | Android/Termux |
|---|---|---|---|
| 服务管理 | `systemctl stop/start/is-active` | `sc.exe stop/start/query`，或 `Restart-Service` 回退 | `sv stop/start/status`（termux-services） |
| 运行中替换 | `rename` 覆盖（inode 替换） | 不可覆盖 → 改名 → 写入 → 启动 | `rename`（同分区） |
| 路径 | `/usr/local/bin`、`/opt` | `C:\Program Files\...`，需管理员 | `$PREFIX/bin`、`$HOME/.local/bin` |
| 权限 | root 或 CAP_NET_ADMIN（视组件） | Administrators/SYSTEM | 当前用户，无 root |
| 特殊约束 | 只读 `/usr` 需 `allowedRoots` 放行 | 杀软锁文件、UAC、服务名大小写 | SELinux 禁止从 `/sdcard` 执行；必须应用私有目录或 `$PREFIX` |
| 构建标签 | `//go:build linux` | `//go:build windows` | `//go:build android`（复用 unix 实现） |

`procd`（OpenWrt）在 MVP 只做接口占位：`manager: procd` 返回
`E_MANAGER_UNSUPPORTED`，V2 再实现。

### 5.4 结果契约

stdout **只输出一行 JSON**（日志走 stderr），最后一行必须可解析：

```json
{
  "schema_version": 1,
  "op_id": "op-7f3c...",
  "node_id": "n-hk-01",
  "state": "succeeded",
  "from_version": "1.9.2",
  "to_version": "1.9.3",
  "steps": [
    { "name": "download", "ok": true, "ms": 812 },
    { "name": "verify", "ok": true, "ms": 41 },
    { "name": "backup", "ok": true, "ms": 95, "backup_id": "nexus-1.9.2-20261213T010203Z-9f2c" },
    { "name": "replace", "ok": true, "ms": 120 },
    { "name": "restart", "ok": true, "ms": 2400 },
    { "name": "verify-version", "ok": true, "ms": 30 }
  ],
  "error": null
}
```

失败时 `state=failed|rolled_back|rollback_failed`，`error` 为
`{"code":"E_...","message":"...","step":"verify"}`。退出码：

| 退出码 | 含义 |
|---|---|
| 0 | 成功（含 skipped/no-op） |
| 10 | 参数/plan 非法 |
| 20 | precheck 失败 |
| 30 | 下载或校验失败 |
| 40 | 备份失败 |
| 50 | 替换失败（已尝试恢复原状） |
| 60 | 重启/服务管理失败 |
| 70 | 版本校验失败 |
| 80 | 回滚失败（高危，需人工） |
| 90 | 内部错误 |

编排器以 JSON 为准，同时校验退出码；两者矛盾 → `E_AGENT_PROTOCOL`，节点 op 失败。

### 5.5 幂等、journal 与崩溃恢复

- agent 在 `<data_dir>/journal/<op_id>.json` 记录 plan 的 sha256 与每一步状态；
  原子写（临时文件 + `rename`）。
- 同一 `op_id` + 同 `plan_sha256` 重入：已成功的步骤跳过（`download` 校验目标哈希、
  `backup` 存在则复用、`replace` 前比对目标哈希），返回当前进度。
- 同一 `op_id` + 不同 `plan_sha256` → `E_PLAN_CONFLICT`，拒绝执行（防重放/串单）。
- `watchtower agent status --op <id> --json` 供编排器对账：返回 journal 中的
  `state`/`step`/`backup_id`/实际版本。
- 替换/重启之间崩溃：journal 处于 `replaced` 但未 `restarted`，重入时先检查服务状态
  与实际版本，再决定“继续启动”还是“回滚”。

### 5.6 安全边界

- agent 以最小必要权限运行；`allowedRoots` 来自编排器 plan 但会被本地配置
  `agent.allowed_roots` 再取交集，防止被伪造 plan 诱导写任意路径。
- 禁止从 `world-writable` 目录执行；备份目录 `0700`；临时文件 `0600`，
  创建时用 `O_EXCL` 防符号链接竞态。
- 不记录配置文件内容到日志（只记路径与 sha256）。
- 下载默认要求 TLS；`file://` 仅在显式配置时允许（离线演练）。

---

## 6. 编排器与灰度（W-12）

### 6.1 状态机

**rollout**：

```
pending ──approve/start──► running ──┬──► succeeded
   │                        │  ▲      ├──► failed
   │                        │  └──pause/resume
   │                        ├──► paused ──abort──► aborting ──► aborted
   │                        └──► aborting ──► aborted | rolled_back
   └──cancel──► cancelled
```

**batch**：`pending → running → verified → succeeded | failed | aborted | rolled_back`

**node_op**：

```
pending → precheck → downloading → verifying_artifact → backing_up
        → replacing → restarting → verifying_health → succeeded
                    └────────── 任一失败 ──────────► failed
failed → rolling_back → rolled_back | rollback_failed
```

规则：

- 只允许表内迁移；非法迁移返回 `E_STATE_TRANSITION` 并记审计。
- 每次迁移：`UPDATE ... WHERE state = <expected>` 乐观并发；影响行数 0 即冲突。
- `succeeded` / `skipped` / `cancelled` / `rolled_back` / `rollback_failed` 为终态；
  终态不可再改，重试必须新建 `node_op`（attempt+1）或新 rollout。

### 6.2 批次规划算法

输入：展开后的候选节点、`canary.count`、`batchSize`、`antiAffinity`、`maxUnavailable`。

```
eligible = filter(nodes, selectors) - {offline, draining, quarantined, protected}
sort(eligible, key = sha256(rollout_id + "\x00" + node_id))       # 确定性
batches = []
canary = pick_first_distinct_zone(eligible, canary.count)         # 尽量跨 zone
batches.append({name:"canary", nodes:canary, soak:canary.soak})
rest = eligible - canary
while rest not empty:
    chunk = greedy_distinct_zone(rest, batchSize, antiAffinity)
    batches.append({name:"wave-"+i, nodes:chunk, soak:0})
```

- 空 `eligible` → 校验期失败 `E_NO_TARGETS`，不创建 rollout。
- 若 `canary.count >= len(eligible)`，则只有一批，soak 后直接完成。
- `maxUnavailable` 对每个批次内的并发做上限；canary 恒为 1。
- 批次内失败阈值：`maxBatchFailures = 1`（canary）/ `max(1, batchSize/3)`（wave）。
- 全局中止：累计失败节点 ≥ `max(2, ceil(0.1 * eligible))`，或连续 2 个批次出现失败
  → 中止 rollout。

### 6.3 健康检查引擎（D2 的判定核心）

检查类型（全部走 `health.Check` 接口）：

| 类型 | 语义 | 失败判定 |
|---|---|---|
| `http` | GET `url`，可带 Host/Header | 连接错误、超时、状态码 ≠ `expectStatus` |
| `tcp` | `net.DialTimeout(address)` | 连接失败/超时 |
| `exec` | 通过节点执行白名单 argv | 退出码 ≠ `expectExit`、超时、输出超限 |
| `version` | 读二进制/服务版本 | 读不到或 ≠ `expect` |

连续失败状态机（每节点独立、按 rollout 维度计数）：

```
state = unknown; succ = 0; fail = 0
after initialDelay, every interval:
    ok = all(checks pass)
    if ok:  succ++; fail = 0
            if succ >= successThreshold: state = healthy
    else:   fail++; succ = 0
            if fail >= failureThreshold: state = unhealthy → 回滚
    if state != healthy and elapsed > verifyTimeout: state = unhealthy → 回滚
```

关键裁决（D2 细化，不改变 D2 语义）：

- **“连续 N 次失败”中的失败 = 检查真实执行并失败**。若控制通道本身不可达
  （nexus exec 连不上、agent 无法拉起），归类为**基础设施故障**：节点置 `offline`，
  rollout `paused`，**不自动回滚**——因为回滚命令同样发不出去，盲目标记会造成
  状态与事实不符。恢复后对账继续。
- **抖动**：一次成功清零失败计数；但 `verifyTimeout` 兜底，长期“时好时坏”仍会回滚，
  防止用偶发成功拖过判据。
- **健康是“升级后仍健康”**，不是“升级前健康”。`initialDelay` 之前的探测结果只记录、
  不计数（服务重启窗口）。
- 每次探测结果都落 `health_checks`（保留 30 天），回滚决策必须能在看板上追溯到
  具体哪几次失败。
- 引擎单线程按 tick 采样：若上一次探测尚未结束（慢检查/超时），跳过本次 tick，
  不并发叠加，避免把“探测拥塞”误判成服务失败。

### 6.4 节点操作执行

```
for each node in batch (bounded by maxUnavailable):
    op = store.ClaimNodeOp(rollout, node)        # pending → precheck，事务
    plan = buildNodePlan(op, artifact, install, backup)
    res = executor.Exec(ctx, node, Request{
        Argv:  [agentBin, "agent", "apply", "--plan", "-", "--plan-sha256", sha],
        Stdin: planJSON,
        Timeout: timeouts.perNode,
    })
    parse result JSON / exit code → store.Advance(op, res)
    if res.failed: rollbackNode(op) unless already rolled back by agent
    start health watcher for node
```

- 执行前把 `plan_json` 落库（审计 + 重放）。
- `agent apply` 自身在失败时**不会**自动回滚（除了 replace 阶段的原路恢复），
  回滚由编排器显式发起，保证“回滚”是一次独立、可审计的操作。
- 编排器与 agent 的时间预算：`perNode` 是 agent 的总预算，exec 超时 = `perNode + 30s`。

### 6.5 回滚算法

按触发源分三层：

1. **节点级（自动，D2）**：健康连续 N 次失败 / 版本不符 / 重启后进程不在 →
   `agent rollback` → 恢复备份 → 版本 == `from_version` → 健康通过 `successThreshold`
   → `rolled_back`。失败 → `rollback_failed`：节点 `quarantined`，rollout `paused`，
   发高危事件，等人工。
2. **批次级（自动）**：批次内失败数 > `maxBatchFailures` → 停止该批次剩余节点 →
   对已升级节点按**逆序**回滚（仍受 `maxUnavailable` 限制）→ batch `rolled_back`
   → rollout `aborted`。
3. **全量级（显式）**：`watchtower rollout rollback <id> --scope fleet` 或剧本
   `rollback.scope: fleet`。按批次逆序、批次内逆序回滚本次升级过的所有节点。

**裁决：默认不自动全量回滚。** 理由：能触发“全量回滚”的通常是系统性问题，此时
全网同时重启会放大故障；默认只回滚失败节点与当前批次，保留已稳定批次的版本，
由人决定是否扩大回滚。`scope: fleet` 必须显式写进剧本（评审可见）。

回滚不改变 `rollouts.to_version`（它记录“本次想升到哪”），节点实际版本记录在
`node_components` 与 `node_ops`，看板同时展示“目标/实际”。

### 6.6 崩溃恢复与对账

`serve` 启动时：

1. 取所有 `state in (pending, running, paused, aborting)` 的 rollout。
2. 对每个未终态 `node_op`：
   - 若 `state ∈ (pending, precheck)`：安全重试（agent 幂等）。
   - 若 `state ∈ (downloading..restarting)`：先 `agent status --op` 读 journal；
     再比对节点实际版本：
     - 实际 == `to_version` → 视为已替换，继续 health；
     - 实际 == `from_version` → 重新执行 apply（幂等）；
     - 都不是 → 标记失败并回滚。
   - 若 `state == verifying_health`：重新开启健康采样。
3. `aborting` → 继续回滚；`paused` 保持暂停，等人 `resume`。
4. 对账全过程写 `node_events` + `audit_log`；对账不做“猜测式成功”。

### 6.7 暂停、中止与人工接管

- `pause`：不再启动新的节点操作；在途操作跑到安全点（succeeded/failed）后停。
- `resume`：从 DB 状态继续，不重建 plan。
- `abort --reason`：停止调度 → 未执行的 `node_ops` 置 `cancelled` →
  回滚当前批次（按 `rollback.scope`）→ `aborted`。
- `rollback <id>`：显式回滚；已 `succeeded` 的 rollout 也允许。
- 所有人工动作要求 `--reason`（≥8 字符），写 `approvals`/`audit_log`，看板可见。

---

## 7. nexus exec 集成（W-13）

### 7.1 接口

```go
// internal/executor
type Target struct {
    NodeID string
    Addr   string // nexus 目标地址/主机名
    OS     string
    Arch   string
}

type Request struct {
    Argv           []string      // 逻辑 argv，不含 shell
    Stdin          []byte        // 可选；plan JSON
    Timeout        time.Duration
    MaxOutputBytes int64         // 默认 64 KiB
    IdempotencyKey string        // op_id，仅用于日志/追踪
}

type Result struct {
    ExitCode  int
    Stdout    []byte
    Stderr    []byte
    Duration  time.Duration
    Truncated bool
}

type Executor interface {
    Exec(ctx context.Context, t Target, req Request) (Result, error)
}
```

实现：

- `NexusExecutor`：调用本机 `nexus` CLI，把 `Argv` 包装为目标平台命令。
- `LocalExecutor`：`exec.CommandContext` 直接跑（单机模式 + e2e 演练）。
- `FakeExecutor`（测试）：按节点/步骤注入延迟、失败、截断输出、伪造 JSON。
- V2：`AgentPullExecutor`（agent 主动长轮询领取任务），接口不变，只换实现。

### 7.2 平台分支与转义（关键正确性点）

编排器不假设目标 shell，自己构造：

- **Unix**：`sh -c 'exec "$0" "$@"' <argv0> <argv1> ...`，每个参数用单引号包裹，
  内部 `'` → `'\''`。不拼接用户输入到脚本文本，只拼经过转义的 argv。
- **Windows**：`powershell -NoProfile -NonInteractive -EncodedCommand <base64(UTF-16LE)>`，
  脚本为 `& 'C:\path\watchtower.exe' 'agent' 'apply' ...`，PS 单引号内 `'` → `''`。
  用 `-EncodedCommand` 规避 cmd/PowerShell 多层引号与 `^ & | %` 转义问题。
- **无 stdin 的传输**：先 `Exec` 一次 `stage-plan`（Unix：`base64 -d > <tmp>`；
  Windows：`[IO.File]::WriteAllBytes`），再 `Exec agent apply --plan-file`；
  两步都校验 sha256，临时文件 `0600`，用完即删。

转义函数 `quotePOSIX` / `quotePowerShell` 必须有表驱动单测，覆盖：空格、单/双引号、
反斜杠、`$`、反引号、`%`、`^`、`&`、`|`、换行、非 ASCII、超长参数。

### 7.3 超时、输出与错误

- `exec.CommandContext` + 进程组（Unix `Setpgid`，Windows `CREATE_NEW_PROCESS_GROUP`），
  超时后 kill 整个进程组，避免 agent 子进程（服务重启脚本）变成孤儿。
- stdout/stderr 各限 64 KiB，超出截断并置 `Truncated`；stdout 只接受最后一行 JSON。
- `nexus` CLI 退出码语义：
  - `0` → 透传 agent 退出码；
  - `124/137`（超时/被杀）→ `E_EXEC_TIMEOUT`；
  - `125`（nexus 自身错误）→ `E_EXEC_TRANSPORT`；
  - 其他非 0 → 仍尝试解析 stdout JSON；解析失败 → `E_EXEC_TRANSPORT`。
- 传输错误分类为 `retryable`（连接失败/超时）与 `fatal`（鉴权/未知主机）；
  retryable 在同一节点操作内最多重试 2 次（指数退避 1s/2s），但**替换步骤不重试**。

### 7.4 单机与测试

- `executor.type=local` 时，`LocalExecutor` 直接在 `serve` 所在机执行 agent
  （dev/演练），节点 `addr` 可为 `local://`。
- e2e 用 `LocalExecutor` + 临时“节点根目录” + 假服务脚本，无需 nexus、无需 root。
- 生产推荐 `nexus`；`ssh` 适配器作为 V2（接口已留）。

---

## 8. 状态看板与 API（W-14）

### 8.1 认证与通用语义

- 除 `GET /v1/healthz`、`GET /v1/version`、静态资源外，全部要求
  `Authorization: Bearer <token>`；token 从 `token_file` 读取，常量时间比较。
- 默认只监听 `127.0.0.1`；绑定非 loopback 时启动打警告并要求显式
  `allow_remote: true`。
- 写操作要求 `Idempotency-Key`（rollout 创建）或 `reason`（暂停/中止/回滚/审批）。
- 错误体：`{"error":{"code":"E_...","message":"...","details":{...}}}`，HTTP 码
  与错误码映射固定（400/403/404/409/422/500）。

### 8.2 端点总览

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/healthz` | 存活 + DB 可读 |
| GET | `/v1/version` | 版本、commit、Go 版本 |
| GET | `/v1/catalog?channel=stable` | 当前缓存清单（含 manifest_id/sha256/验签状态） |
| POST | `/v1/catalog/refresh` | 重新拉取并验签（body: `{channel}`） |
| POST | `/v1/playbooks/validate` | 只校验不落库；返回展开后的 plan 摘要 |
| POST | `/v1/playbooks/plan` | 返回完整 plan（脱敏 URL token） |
| POST | `/v1/rollouts` | 创建：`{playbook_yaml, dry_run, idempotency_key, confirm:{protected, downgrade, reason}}` |
| GET | `/v1/rollouts` | 列表（state/component/时间过滤） |
| GET | `/v1/rollouts/{id}` | 详情：批次、节点 op、健康摘要 |
| POST | `/v1/rollouts/{id}/approve` | 人工门禁（D3/手动审批） |
| POST | `/v1/rollouts/{id}/pause` | 暂停 |
| POST | `/v1/rollouts/{id}/resume` | 继续 |
| POST | `/v1/rollouts/{id}/abort` | 中止 + 按范围回滚 |
| POST | `/v1/rollouts/{id}/rollback` | 显式回滚（可 `scope=fleet`） |
| GET | `/v1/nodes`、`/v1/nodes/{id}` | 节点与已装组件 |
| POST | `/v1/nodes/{id}/drain`、`/undrain` | 排空/恢复 |
| GET | `/v1/events` | SSE，支持 `Last-Event-ID` |
| GET | `/v1/metrics` | 文本指标 |
| GET | `/` | 看板（go:embed） |

### 8.3 事件流

`node_events` 是唯一事件源，SSE 直接读表：

```
id: 1024
event: node_op
data: {"rollout_id":"ro-...","node_id":"n-hk-01","op_id":"op-...","state":"restarting","at":"..."}
```

事件类型：`rollout_state`、`batch_state`、`node_op`、`health`、`rollback`、`audit`。
断线重连用 `Last-Event-ID` 从 `seq` 续传；保留 90 天。

### 8.4 看板（最小可用）

- 单页 HTML + 原生 JS（无 Node 构建链），`go:embed`。
- 三个视图：rollout 列表/详情（批次进度条、每节点状态、失败原因）、节点与版本矩阵、
  catalog 版本列表（验签状态/过期时间）。
- 操作按钮只调用上面的 API；token 存 `sessionStorage`，不落 cookie。
- 不做 RBAC/多租户；MVP 单 token，审计记录 actor（token 名称）。

---

## 9. SQLite 存储 schema

### 9.1 连接与迁移

- 驱动：`modernc.org/sqlite`（纯 Go，`CGO_ENABLED=0`）。
- DSN：`file:<data_dir>/watchtower.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)`。
- 迁移文件 `internal/store/migrations/0001_init.sql`，按文件名排序、单事务应用，
  记录到 `schema_migrations`；**只前进**。
- 启动顺序：打开 DB → 取 `settings` 单写者租约（`BEGIN IMMEDIATE` 检查 owner +
  `expires_at`）→ 若需迁移，先 `VACUUM INTO backups/watchtower-<ts>.db` → 迁移 →
  对账（§6.6）→ 开始监听。
- 单写者：`settings` 里 `serve_owner`/`serve_expires_at`，每 15s 续租；旧 owner
  过期后可被接管（同一时刻仍只有一个进程能拿到 `BEGIN IMMEDIATE`）。
- 节点清单同步：启动时与每次 `node add/remove/drain` 后，把 `nodes.json` upsert 到
  `nodes`/`node_components`（缺失的组件名先 upsert 到 `components`，避免外键失败）；
  从文件消失的节点标记 `offline` 并保留历史，不级联删除（`node_ops` 需要追溯）。

### 9.2 DDL（0001_init.sql）

```sql
CREATE TABLE schema_migrations (
  version    INTEGER PRIMARY KEY,
  applied_at TEXT NOT NULL
);

CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE components (
  name          TEXT PRIMARY KEY,
  kind          TEXT NOT NULL DEFAULT 'binary',
  protected     INTEGER NOT NULL DEFAULT 0,   -- D3
  default_service TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL
);

CREATE TABLE catalog_manifests (
  id          INTEGER PRIMARY KEY,
  channel     TEXT NOT NULL,
  sequence    INTEGER NOT NULL,
  issued_at   TEXT NOT NULL,
  expires_at  TEXT NOT NULL,
  sha256      TEXT NOT NULL,
  key_id      TEXT NOT NULL,
  raw         BLOB NOT NULL,                  -- 签名字节，供审计/重验
  fetched_at  TEXT NOT NULL,
  UNIQUE (channel, sequence)
);

CREATE TABLE catalog_versions (
  manifest_id INTEGER NOT NULL REFERENCES catalog_manifests(id) ON DELETE CASCADE,
  component   TEXT NOT NULL,
  version     TEXT NOT NULL,
  min_from_json TEXT NOT NULL DEFAULT '[]',
  min_agent_version TEXT NOT NULL DEFAULT '',
  notes       TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (manifest_id, component, version)
);

CREATE TABLE catalog_artifacts (
  manifest_id INTEGER NOT NULL,
  component   TEXT NOT NULL,
  version     TEXT NOT NULL,
  os          TEXT NOT NULL,
  arch        TEXT NOT NULL,
  format      TEXT NOT NULL,
  url         TEXT NOT NULL,
  sha256      TEXT NOT NULL,
  size_bytes  INTEGER NOT NULL,
  entrypoint  TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (manifest_id, component, version, os, arch),
  FOREIGN KEY (manifest_id, component, version)
    REFERENCES catalog_versions(manifest_id, component, version) ON DELETE CASCADE
);

CREATE TABLE nodes (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  addr          TEXT NOT NULL,
  os            TEXT NOT NULL,
  arch          TEXT NOT NULL,
  role          TEXT NOT NULL DEFAULT 'worker'
                CHECK (role IN ('worker','control-plane')),
  groups_json   TEXT NOT NULL DEFAULT '[]',
  labels_json   TEXT NOT NULL DEFAULT '{}',
  status        TEXT NOT NULL DEFAULT 'unknown'
                CHECK (status IN ('unknown','online','offline','draining','quarantined')),
  agent_version TEXT NOT NULL DEFAULT '',
  last_seen_at  TEXT,
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL
);

CREATE TABLE node_components (
  node_id        TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  component      TEXT NOT NULL REFERENCES components(name),
  current_version TEXT NOT NULL DEFAULT '',
  install_path   TEXT NOT NULL,
  service_name   TEXT NOT NULL DEFAULT '',
  manager        TEXT NOT NULL DEFAULT 'systemd'
                 CHECK (manager IN ('systemd','windows','termux','procd')),
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (node_id, component)
);

CREATE TABLE rollouts (
  id              TEXT PRIMARY KEY,
  playbook_name   TEXT NOT NULL,
  playbook_sha256 TEXT NOT NULL,
  playbook_yaml   TEXT NOT NULL,
  plan_sha256     TEXT NOT NULL,
  plan_json       TEXT NOT NULL,
  component       TEXT NOT NULL REFERENCES components(name),
  from_versions_json TEXT NOT NULL DEFAULT '[]',
  to_version      TEXT NOT NULL,
  manifest_id     INTEGER NOT NULL REFERENCES catalog_manifests(id),
  state           TEXT NOT NULL
                  CHECK (state IN ('pending','running','paused','aborting',
                                   'succeeded','failed','aborted','rolled_back','cancelled')),
  operator        TEXT NOT NULL,
  reason          TEXT NOT NULL DEFAULT '',
  abort_reason    TEXT NOT NULL DEFAULT '',
  created_at      TEXT NOT NULL,
  started_at      TEXT,
  finished_at     TEXT
);

-- 同一组件最多一个活跃 rollout
CREATE UNIQUE INDEX ux_rollouts_active
  ON rollouts(component)
  WHERE state IN ('pending','running','paused','aborting');

CREATE TABLE rollout_batches (
  rollout_id TEXT NOT NULL REFERENCES rollouts(id) ON DELETE CASCADE,
  idx        INTEGER NOT NULL,
  name       TEXT NOT NULL,
  state      TEXT NOT NULL
             CHECK (state IN ('pending','running','verified','succeeded','failed','aborted','rolled_back')),
  node_count INTEGER NOT NULL,
  soak_ms    INTEGER NOT NULL DEFAULT 0,
  started_at TEXT,
  finished_at TEXT,
  PRIMARY KEY (rollout_id, idx)
);

CREATE TABLE node_ops (
  id          TEXT PRIMARY KEY,
  rollout_id  TEXT NOT NULL REFERENCES rollouts(id) ON DELETE CASCADE,
  batch_idx   INTEGER NOT NULL,
  node_id     TEXT NOT NULL REFERENCES nodes(id),
  component   TEXT NOT NULL,
  from_version TEXT NOT NULL DEFAULT '',
  to_version  TEXT NOT NULL,
  plan_json   TEXT NOT NULL,
  state       TEXT NOT NULL
              CHECK (state IN ('pending','precheck','downloading','verifying_artifact',
                               'backing_up','replacing','restarting','verifying_health',
                               'succeeded','skipped','cancelled','failed','rolling_back',
                               'rolled_back','rollback_failed')),
  attempt     INTEGER NOT NULL DEFAULT 1,
  backup_id   TEXT,
  error_code  TEXT NOT NULL DEFAULT '',
  error_detail TEXT NOT NULL DEFAULT '',
  started_at  TEXT,
  finished_at TEXT,
  updated_at  TEXT NOT NULL,
  UNIQUE (rollout_id, node_id)
);

CREATE INDEX ix_node_ops_state ON node_ops(rollout_id, state);

CREATE TABLE node_op_steps (
  op_id      TEXT NOT NULL REFERENCES node_ops(id) ON DELETE CASCADE,
  seq        INTEGER NOT NULL,
  step       TEXT NOT NULL,
  state      TEXT NOT NULL,
  started_at TEXT NOT NULL,
  finished_at TEXT,
  exit_code  INTEGER,
  output     TEXT NOT NULL DEFAULT '',   -- 截断到 4 KiB
  PRIMARY KEY (op_id, seq)
);

CREATE TABLE health_checks (
  id          INTEGER PRIMARY KEY,
  rollout_id  TEXT REFERENCES rollouts(id) ON DELETE SET NULL,
  node_id     TEXT NOT NULL,
  check_name  TEXT NOT NULL,
  ok          INTEGER NOT NULL,
  latency_ms  INTEGER NOT NULL DEFAULT 0,
  status_code INTEGER,
  detail      TEXT NOT NULL DEFAULT '',
  at          TEXT NOT NULL
);

CREATE INDEX ix_health_node_at ON health_checks(node_id, at DESC);
CREATE INDEX ix_health_rollout ON health_checks(rollout_id, at DESC);

CREATE TABLE backups (
  id          TEXT PRIMARY KEY,
  node_id     TEXT NOT NULL,
  component   TEXT NOT NULL,
  version     TEXT NOT NULL,
  path        TEXT NOT NULL,
  sha256      TEXT NOT NULL,
  size_bytes  INTEGER NOT NULL,
  files_json  TEXT NOT NULL DEFAULT '[]',
  state       TEXT NOT NULL DEFAULT 'available'
              CHECK (state IN ('available','restored','pruned','missing')),
  created_at  TEXT NOT NULL
);

CREATE INDEX ix_backups_node_component ON backups(node_id, component, created_at DESC);

CREATE TABLE approvals (
  id         INTEGER PRIMARY KEY,
  rollout_id TEXT NOT NULL,
  scope      TEXT NOT NULL,   -- protected | downgrade | manual-gate | fleet-rollback
  actor      TEXT NOT NULL,
  reason     TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE node_events (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  rollout_id   TEXT,
  node_id      TEXT,
  type         TEXT NOT NULL,
  payload_json TEXT NOT NULL,
  at           TEXT NOT NULL
);

CREATE INDEX ix_events_rollout ON node_events(rollout_id, seq);
CREATE INDEX ix_events_at ON node_events(at);

CREATE TABLE audit_log (
  id          INTEGER PRIMARY KEY,
  at          TEXT NOT NULL,
  actor       TEXT NOT NULL,
  action      TEXT NOT NULL,
  target      TEXT NOT NULL,
  detail_json TEXT NOT NULL DEFAULT '{}'
);

CREATE INDEX ix_audit_at ON audit_log(at);
```

SQLite 没有 `CHECK` 之外的触发器式保护；**D3 的“保护节点不得有 node_op”由代码 +
校验 + 审计三层保证**，不靠数据库触发器（跨表条件触发器易写错且难测试）。
可选加一条防御性触发器（W-02 决定）：

```sql
-- 可选：直接塞库也拦得住；但正常路径应先在 API 层拒绝
CREATE TRIGGER trg_node_ops_protected
BEFORE INSERT ON node_ops
FOR EACH ROW
WHEN EXISTS (
  SELECT 1 FROM nodes n
  WHERE n.id = NEW.node_id
    AND (n.role = 'control-plane'
         OR json_extract(n.labels_json, '$.protected') = 1)
)
   OR EXISTS (
  SELECT 1 FROM components c
  WHERE c.name = NEW.component AND c.protected = 1
)
BEGIN
  SELECT RAISE(ABORT, 'protected node');
END;
```

### 9.3 关键事务

1. **创建 rollout**（一个 `BEGIN IMMEDIATE`）：
   校验 catalog/manifest 存在 → 插入 `rollouts`（保护目标强制 `state=pending`）→
   必要时插入 `approvals(scope=protected|downgrade)` → 插入 `rollout_batches` →
   插入全部 `node_ops`（`pending`）→ 插入 `node_events`/`audit_log`。
   任一唯一约束冲突（活跃 rollout）→ 整体回滚，返回 `E_ROLLOUT_CONFLICT`。
2. **领取节点 op**：`SELECT ... WHERE state='pending' ORDER BY batch_idx, id LIMIT 1`
   → `UPDATE node_ops SET state='precheck' WHERE id=? AND state='pending'`
   → 影响行数 1 才执行。
3. **推进状态**：`UPDATE node_ops SET state=?, error_code=?, updated_at=? WHERE id=? AND state=?`
   + 追加 `node_op_steps` + `node_events`，同一事务。
4. **批次完成判定**：统计该批次 node_ops 终态数 == `node_count` 时，在事务内
   计算 success/failed/cancelled（`cancelled` 不计入失败）→ 更新 batch/rollout；
   避免两个 worker 重复判定。
5. **回滚**：插入新的 `node_op_steps`（`step=rollback`）+ 状态迁移，
   不删除旧 step；`backups.state` 从 `available` → `restored`。

### 9.4 不变量

- 一个组件同一时刻最多一个活跃 rollout（部分唯一索引）。
- `node_ops(rollout_id, node_id)` 唯一；重试只能在同一 op 内 attempt+1。
- `from_version != to_version`（no-op 在 plan 阶段标记 `skipped`，不建 op）。
- 所有状态迁移必须带 `WHERE state=<旧值>`；禁止无条件 UPDATE。
- `rollouts.plan_json`、`playbook_yaml`、`catalog_manifests.raw` 一经写入不可修改
  （无 UPDATE 路径；审计可重放）。
- `health_checks` 只增不改；`audit_log` 只增不改。
- 终态 node_op 不再有新的 step；`rollback_failed` 之后只能人工处理。

### 9.5 保留与清理

| 表 | 保留 | 方式 |
|---|---|---|
| `health_checks` | 30 天（可配） | 每日删 `at < now-30d`，分批 1000 行 |
| `node_events` | 90 天 | 同上，且只删已终态 rollout 的事件 |
| `audit_log` | 365 天 | 同上 |
| `catalog_manifests` | 每 channel 最近 10 份 | 保留被 rollout 引用的（`FK` 阻止删除） |
| `backups`（DB 记录） | 随节点清理同步 | `state=pruned` |
| `rollouts` | 永久（体积小） | 只归档不删除 |

`VACUUM` 不在线执行；每月维护窗口 `VACUUM INTO` 新库后原子替换。

---

## 10. Go 接口草案

> 以下为签名级草案，字段可在 W-02 微调，但**接口职责与方向**以本节为准。
> 所有 `context.Context` 参数省略展示，实际实现必须带。

### 10.1 catalog

```go
package catalog

type Manifest struct {
    SchemaVersion int         `json:"schema_version"`
    Channel       string      `json:"channel"`
    Sequence      int64       `json:"sequence"`
    IssuedAt      time.Time   `json:"issued_at"`
    ExpiresAt     time.Time   `json:"expires_at"`
    KeyID         string      `json:"key_id"`
    Components    []Component `json:"components"`
}

type Component struct {
    Name      string    `json:"name"`
    Protected bool      `json:"protected"`
    Versions  []Version `json:"versions"`
}

type Version struct {
    Version         string     `json:"version"`
    MinFrom         []string   `json:"min_from,omitempty"`
    MinAgentVersion string     `json:"min_agent_version,omitempty"`
    Notes           string     `json:"notes,omitempty"`
    Artifacts       []Artifact `json:"artifacts"`
}

type Artifact struct {
    OS         string `json:"os"`
    Arch       string `json:"arch"`
    Format     string `json:"format"`
    URL        string `json:"url"`
    SHA256     string `json:"sha256"`
    SizeBytes  int64  `json:"size_bytes"`
    Entrypoint string `json:"entrypoint,omitempty"`
}

type TrustedKey struct {
    ID        string
    PublicKey ed25519.PublicKey
}

type Verifier interface {
    Verify(raw, sig []byte, keys []TrustedKey) (keyID string, err error)
}

type Source interface {
    Fetch(channel string) (raw, sig []byte, err error)
}

type Store interface {
    Latest(channel string) (*Manifest, int64, error) // manifest, id
    Get(id int64) (*Manifest, error)
    Put(m *Manifest, raw []byte) (int64, error)
}

type Service struct { /* source, verifier, store, clock, keys, maxAge */ }

func (s *Service) Refresh(channel string) (*Manifest, error)
func (s *Service) Select(m *Manifest, component, version, os, arch string) (*Artifact, error)
func CompareVersion(a, b string) (int, error) // semver
```

### 10.2 spec / playbook / plan

```go
package spec

// Duration 是 yaml/json 都可解析的 time.Duration（"20s"/"1h30m"），实现 UnmarshalYAML。
type Duration time.Duration

type Health struct {
    InitialDelay     Duration `yaml:"initialDelay" json:"initial_delay"`
    Interval         Duration `yaml:"interval" json:"interval"`
    Timeout          Duration `yaml:"timeout" json:"timeout"`
    SuccessThreshold int      `yaml:"successThreshold" json:"success_threshold"`
    FailureThreshold int      `yaml:"failureThreshold" json:"failure_threshold"` // D2
    VerifyTimeout    Duration `yaml:"verifyTimeout" json:"verify_timeout"`
    Checks           []Check  `yaml:"checks" json:"checks"`
}

type Check struct {
    Name         string   `yaml:"name" json:"name"`
    Type         string   `yaml:"type" json:"type"`
    URL          string   `yaml:"url" json:"url,omitempty"`
    Address      string   `yaml:"address" json:"address,omitempty"`
    Argv         []string `yaml:"argv" json:"argv,omitempty"`
    ExpectStatus int      `yaml:"expectStatus" json:"expect_status,omitempty"`
    ExpectExit   int      `yaml:"expectExit" json:"expect_exit,omitempty"`
    Expect       string   `yaml:"expect" json:"expect,omitempty"`
    Timeout      Duration `yaml:"timeout" json:"timeout"`
}

type Rollback struct {
    Automatic  bool   `yaml:"automatic" json:"automatic"`
    Scope      string `yaml:"scope" json:"scope"` // batch | fleet
    MaxAttempts int   `yaml:"maxAttempts" json:"max_attempts"`
    KeepBackups int   `yaml:"keepBackups" json:"keep_backups"`
}
```

```go
package playbook

type Playbook struct {
    APIVersion string   `yaml:"apiVersion"`
    Kind       string   `yaml:"kind"`
    Metadata   Metadata `yaml:"metadata"`
    Spec       Spec     `yaml:"spec"`
}

type Metadata struct {
    Name        string `yaml:"name"`
    Description string `yaml:"description"`
}

type Spec struct {
    Component string        `yaml:"component"`
    Target    Target        `yaml:"target"`
    Selectors Selectors     `yaml:"selectors"`
    Strategy  Strategy      `yaml:"strategy"`
    Health    spec.Health   `yaml:"health"`
    Rollback  spec.Rollback `yaml:"rollback"`
    Gates     Gates         `yaml:"gates"`
    Timeouts  Timeouts      `yaml:"timeouts"`
}

type Target struct {
    Channel string `yaml:"channel"`
    Version string `yaml:"version"`
}

type Selectors struct {
    Groups  []string          `yaml:"groups"`
    Labels  map[string]string `yaml:"labels"`
    Exclude []string          `yaml:"exclude"`
}

type Strategy struct {
    Type           string        `yaml:"type"`
    Canary         Canary        `yaml:"canary"`
    BatchSize      int           `yaml:"batchSize"`
    MaxUnavailable int           `yaml:"maxUnavailable"`
    Interval       spec.Duration `yaml:"interval"`
    AntiAffinity   string        `yaml:"antiAffinity"`
}

type Canary struct {
    Count int           `yaml:"count"`
    Soak  spec.Duration `yaml:"soak"`
}

type Gates struct {
    ManualApproval   bool `yaml:"manualApproval"`
    ConfirmProtected bool `yaml:"confirmProtected"`
}

type Timeouts struct {
    PerNode spec.Duration `yaml:"perNode"`
    Total   spec.Duration `yaml:"total"`
}

func Parse(r io.Reader) (*Playbook, error) // 严格 yaml.v3，KnownFields
func (p *Playbook) Validate(in ValidateInput) (*plan.Plan, error)

type ValidateInput struct {
    Catalog          *catalog.Manifest
    Nodes            []inventory.Node
    ServeNodeID      string
    AgentBin         string
    AllowDowngrade   bool
    ConfirmProtected bool
    ApprovalScope    string // 已有审批记录的 scope，空表示无
    Now              time.Time
}
```

```go
package plan

type Plan struct {
    SchemaVersion  int           `json:"schema_version"`
    RolloutID      string        `json:"rollout_id"`
    Component      string        `json:"component"`
    ToVersion      string        `json:"to_version"`
    FromVersions   []string      `json:"from_versions"`
    ManifestID     int64         `json:"manifest_id"`
    ManifestSHA256 string        `json:"manifest_sha256"`
    Batches        []Batch       `json:"batches"`
    Health         spec.Health   `json:"health"`
    Rollback       spec.Rollback `json:"rollback"`
}

type Batch struct {
    Index int          `json:"index"`
    Name  string       `json:"name"`
    Nodes []NodeRef    `json:"nodes"`
    Soak  spec.Duration `json:"soak"`
}

type NodeRef struct {
    ID, Name, Addr, OS, Arch string
    FromVersion              string
    Artifact                 catalog.Artifact
    InstallPath, Service     string
    Manager                  string
    VersionArgv              []string // 默认 [InstallPath,"version","--json"]
}

func Canonical(p *Plan) ([]byte, error) // 字段序固定、无空白；用于 sha256
```

### 10.3 inventory / executor

```go
package inventory

type Node struct {
    ID, Name, Addr, OS, Arch string
    Role                     string
    Groups                   []string
    Labels                   map[string]string
    Status                   string
    AgentVersion             string
    Components               map[string]Installed
}

type Installed struct {
    Version     string
    Path        string
    Service     string
    Manager     string
}

type Inventory interface {
    Snapshot() ([]Node, error)
    Get(nodeID string) (Node, error)
    SetStatus(nodeID, status, reason string) error
}

// internal/executor —— 见 §7.1：Executor / Request / Result / Target
```

### 10.4 health / orchestrator / agent

```go
package health

type Outcome struct {
    OK         bool
    Latency    time.Duration
    StatusCode int
    Detail     string
}

type Check interface {
    Name() string
    Run(ctx context.Context, target executor.Target, node inventory.Node) Outcome
}

type Verdict struct {
    Healthy              bool
    ConsecutiveFailures  int
    ConsecutiveSuccesses int
    Reason               string
}

type Runner interface {
    // 在 initialDelay 之后按 interval 采样，直到 healthy / unhealthy / ctx 取消
    Verify(ctx context.Context, node inventory.Node, policy spec.Health, toVersion string) (Verdict, error)
}
```

```go
package orchestrator

type Engine interface {
    Create(ctx context.Context, playbookYAML []byte, actor string, opts CreateOptions) (string, error)
    Approve(ctx context.Context, rolloutID, actor, reason string) error
    Start(ctx context.Context, rolloutID string) error
    Pause(ctx context.Context, rolloutID, actor, reason string) error
    Resume(ctx context.Context, rolloutID string) error
    Abort(ctx context.Context, rolloutID, actor, reason string) error
    Rollback(ctx context.Context, rolloutID, actor, reason string, scope string) error
    Run(ctx context.Context) error // 调度循环，直到 ctx 取消
}

type Reconciler interface {
    Reconcile(ctx context.Context) error // 启动对账，见 §6.6
}
```

```go
package agent

type Plan struct { /* 见 §5.1 */ }

type Result struct {
    SchemaVersion int        `json:"schema_version"`
    OpID          string     `json:"op_id"`
    NodeID        string     `json:"node_id"`
    State         string     `json:"state"`
    FromVersion   string     `json:"from_version"`
    ToVersion     string     `json:"to_version"`
    Steps         []StepResult `json:"steps"`
    Error         *AgentError  `json:"error"`
}

type Applier interface {
    Apply(ctx context.Context, p Plan) Result
    Rollback(ctx context.Context, p Plan) Result
    Status(opID string) (Result, error)
}

type Downloader interface {
    Fetch(ctx context.Context, a catalog.Artifact, dst string) (sha256 string, err error)
}

type ServiceManager interface {
    Status(ctx context.Context) (State, error)
    Stop(ctx context.Context) error
    Start(ctx context.Context) error
    Restart(ctx context.Context) error
}

type Backups interface {
    Create(ctx context.Context, spec BackupSpec) (Backup, error)
    Restore(ctx context.Context, id string) error
    Prune(ctx context.Context, keep int) error
}
```

### 10.5 store

```go
package store

type Store interface {
    // migrations
    Migrate(ctx context.Context) error

    // catalog
    PutManifest(ctx context.Context, m *catalog.Manifest, raw []byte) (int64, error)
    LatestManifest(ctx context.Context, channel string) (*catalog.Manifest, int64, error)

    // rollout lifecycle
    CreateRollout(ctx context.Context, spec RolloutSpec) (string, error)
    GetRollout(ctx context.Context, id string) (*Rollout, error)
    ListRollouts(ctx context.Context, f RolloutFilter) ([]Rollout, error)
    TransitionRollout(ctx context.Context, id, from, to, reason string) error
    ClaimNodeOp(ctx context.Context, rolloutID string) (*NodeOp, error)
    AdvanceNodeOp(ctx context.Context, id, from, to string, patch NodeOpPatch) error
    AppendStep(ctx context.Context, opID string, step StepRecord) error
    FinishBatchIfDone(ctx context.Context, rolloutID string, idx int) (BatchOutcome, error)

    // health / events / audit
    RecordHealth(ctx context.Context, h HealthRecord) error
    AppendEvent(ctx context.Context, e Event) (int64, error)
    EventsSince(ctx context.Context, seq int64, limit int) ([]Event, error)
    Audit(ctx context.Context, a AuditRecord) error

    // single-writer lease
    AcquireLease(ctx context.Context, owner string, ttl time.Duration) error
    RenewLease(ctx context.Context, owner string) error
}
```

---

## 11. 关键算法/协议裁决汇总

| # | 议题 | 裁决 | 被否方案与理由 |
|---|---|---|---|
| A1 | agent 形态 | **短进程 + nexus exec 推送** | 常驻 daemon 拉模式：自升级/端口/守护复杂，留 V2 |
| A2 | 计划传输 | **stdin JSON + plan_sha256**，无 stdin 时两步落盘 | argv 内联 JSON：长度/转义/进程列表泄露 |
| A3 | 结果回传 | **stdout 单行 JSON + 退出码** | 回调 HTTP：要求节点到编排器入站连通性 |
| A4 | 目录格式 | **JSON + 分离 Ed25519 签名（原始字节）** | YAML：签名字节歧义；JCS：实现复杂、跨语言坑 |
| A5 | 目录防重放 | **channel 单调 sequence + expires_at** | 仅 TLS/时间戳：无法防旧清单重放 |
| A6 | 制品信任 | **签名清单内的 SHA-256 + size**，URL 不参与信任 | 仅 HTTPS + 域名：镜像/对象存储被替换即失守 |
| A7 | 剧本格式 | **YAML，严格字段，无模板/条件**（D1） | 通用 DSL/脚本：图灵完备、难审计 |
| A8 | 健康判据 | **连续 failureThreshold（默认 3）次失败**（D2） | 单次失败即回滚：抖动误伤；滑动窗口：语义模糊 |
| A9 | 不可达 | **基础设施故障 → 暂停 + 节点 offline**，不回滚 | 一律回滚：回滚命令也发不出，状态会撒谎 |
| A10 | 批次排序 | **hash(rollout_id,node_id) + zone 反亲和** | 按主机名/随机：不可复现或分布偏斜 |
| A11 | 回滚范围 | **默认 batch；fleet 需显式** | 默认全量：系统性故障时放大爆炸半径 |
| A12 | 保护管理端 | **校验 + 运行时 + 审批三层**（D3） | 只在 selector 排除：配置漂移即失效 |
| A13 | 写入模型 | **单 serve 进程 + BEGIN IMMEDIATE + 部分唯一索引** | 多进程写/分布式锁：MVP 无收益 |
| A14 | Windows 替换 | **stop → rename 旧 → rename 新 → start** | 覆盖运行中 exe：Windows 直接拒绝 |
| A15 | 备份粒度 | **二进制 + 服务定义 + 声明式配置清单** | 整目录快照：体积/敏感数据/不可控 |
| A16 | 版本比较 | **严格 semver 2.0，禁止非 semver** | 字符串比较：`1.10 < 1.9` 事故 |
| A17 | 可观测 | **slog + /metrics + SSE + embed 看板** | 引入 Prometheus/Grafana 依赖：违背最小化 |
| A18 | 依赖预算 | **仅 sqlite + yaml.v3** | 引入 cobra/viper/logrus：收益低、体积大 |

---

## 12. 错误码与失败语义

| 码 | 阶段 | 可重试 | 处理 |
|---|---|---|---|
| `E_PLAYBOOK_INVALID` | 校验 | 否 | 返回字段路径，拒绝创建 |
| `E_PROTECTED_TARGET` | 校验 | 否 | D3 拒绝；提示需审批 + `confirmProtected` |
| `E_APPROVAL_REQUIRED` | 校验/启动 | 否 | 等人工审批 |
| `E_VERSION_GATE` | 校验 | 否 | 列出不满足 `min_from` 的节点 |
| `E_NO_TARGETS` | 校验 | 否 | selector 无匹配 |
| `E_ROLLOUT_CONFLICT` | 创建 | 否 | 该组件已有活跃 rollout |
| `E_CATALOG_*` | 拉取 | 是（网络） | 签名/过期/重放不重试 |
| `E_AGENT_TOO_OLD` | 执行前 | 否 | 先手工升级 agent |
| `E_EXEC_TRANSPORT` | 执行 | 是（2 次） | 节点 offline + 暂停 |
| `E_EXEC_TIMEOUT` | 执行 | 是（仅非替换步） | 超时按失败处理 |
| `E_AGENT_PROTOCOL` | 执行 | 否 | JSON/退出码矛盾，节点失败 |
| `E_PLAN_CONFLICT` | 执行 | 否 | 同 op 不同 plan，拒绝 |
| `E_VERSION_DRIFT` | precheck | 否 | 实际版本 ≠ from，需人工确认 |
| `E_ARTIFACT_HASH` | 下载 | 是（1 次） | 重新下载仍失败则回滚 |
| `E_BACKUP_FAILED` | 备份 | 否 | 不替换，节点失败 |
| `E_REPLACE_FAILED` | 替换 | 否 | 原路恢复后回滚 |
| `E_RESTART_FAILED` | 重启 | 否 | 回滚 |
| `E_VERSION_MISMATCH` | 验证 | 否 | 回滚 |
| `E_ROLLBACK_FAILED` | 回滚 | 否 | 暂停 + 隔离 + 告警 |
| `E_STATE_TRANSITION` | 任意 | 否 | 并发冲突，记录并跳过 |
| `E_MANAGER_UNSUPPORTED` | precheck | 否 | 平台不支持 |

失败语义：**节点失败 ≠ rollout 必然失败**。单个节点在阈值内失败会被回滚，rollout
继续；超过批次/全局阈值才中止。任何 `E_ROLLBACK_FAILED` 都会直接暂停 rollout。

---

## 13. 可观测性与审计

- **日志**：`slog` JSON，字段固定 `ts/level/msg/rollout_id/node_id/op_id/step/error_code`；
  不打印 token、配置内容、制品 URL 的签名参数。
- **指标**（`/metrics` 文本）：
  `watchtower_rollouts_total{state}`、`watchtower_node_ops_total{state}`、
  `watchtower_health_failures_total{component}`、`watchtower_rollbacks_total{result}`、
  `watchtower_node_op_duration_seconds`（histogram 简化成 sum/count）、
  `watchtower_catalog_age_seconds{channel}`。
- **事件**：所有状态迁移进 `node_events`，看板/SSE 消费；事件不可修改。
- **审计**：创建/审批/暂停/中止/回滚/节点增删/目录刷新/降级，全部写 `audit_log`
  （`actor` 来自 token 名称或 CLI `--actor`）。
- **告警建议**：`rollback_failed`、`catalog_expired`、`node_offline > 10m`、
  `rollout_paused > 30m` 应接外部告警（MVP 只暴露指标/事件，不内置通知）。

---

## 14. 测试策略与三平台 CI

### 14.1 原则

- 纯函数优先：catalog 解析/验签、semver、playbook 校验、批次规划、健康状态机、
  转义函数都做成可单测的纯逻辑，时间/网络/文件系统全部注入。
- **假节点**是可编程的：`testutil.FakeNode` 实现 agent 语义（成功/指定步骤失败/
  健康失败 N 次/下载损坏/重启后崩溃/回滚失败），e2e 不依赖真实服务。
- 每个失败码至少一个用例；每个不变量至少一个“试图破坏它”的用例。
- e2e 用 `LocalExecutor` + 临时目录 + 假服务脚本，CI 无 root、无 nexus 也能跑。

### 14.2 分层

| 层 | 范围 | 关键用例 |
|---|---|---|
| 单元 | 纯函数/小结构 | 验签（篡改/错 key/过期/重放/sequence 相等）、semver、剧本校验正反例、批次确定性、健康状态机（抖动/超时）、POSIX/PS 转义、解包路径穿越、状态迁移表 |
| 组件 | store/agent/api（无网络） | 迁移幂等、并发领取唯一性、事务回滚、journal 重入、备份/恢复哈希、SSE 游标 |
| 集成 | store + orchestrator + FakeExecutor + FakeNode | 金丝雀成功推进、健康失败回滚、批次阈值、保护节点拒绝、降级审批、暂停/恢复 |
| e2e | 真二进制 + LocalExecutor + 临时节点根 | 假目标升级演练（W-15）：成功/失败/崩溃恢复/篡改/保护 |
| 竞态 | `go test -race` | 调度循环 + 健康循环 + SSE 并发 |
| 跨平台 | 交叉编译 + Windows 原生 | 构建/测试编译/转义/服务管理假实现 |

### 14.3 关键用例（验收级）

1. **happy path**：2 批 × 2 节点，canary soak 后 wave 推进，最终全部 `succeeded`，
   磁盘版本 == 目标，备份只剩 2 份。
2. **canary 健康失败**：连续 3 次失败 → canary 节点 `rolled_back`，wave 节点
   **从未被触碰**（`node_ops` 保持 `pending`，abort 时置 `cancelled`），
   rollout `aborted`。
3. **抖动**：成功/失败交替但 `verifyTimeout` 内未达 `successThreshold` → 回滚。
4. **控制通道不可达**：健康探测期间 exec 连不上 → rollout `paused`、节点 `offline`、
   **无回滚 op**；恢复后 `resume` 继续。
5. **回滚失败**：agent 回滚退出码 80 → 节点 `quarantined`、rollout `paused`、
   `E_ROLLBACK_FAILED` 事件。
6. **制品篡改**：sha256 不匹配 → `E_ARTIFACT_HASH`，目标文件未被替换，
   `.new` 临时文件被清理。
7. **编排器崩溃**：在 `restarting` 阶段 kill -9 → 重启对账：读 journal + 实际版本，
   不重复备份/替换，最终状态正确。
8. **保护节点**：selector 命中 `role=control-plane` → 校验拒绝；加审批 +
   `confirmProtected` 后允许，但审计可查。
9. **降级**：目标低于当前版本 → 拒绝；`--allow-downgrade --reason` + 审批 → 允许。
10. **Windows 路径**：转义表驱动用例 + Windows CI 原生跑 `agent --help`/假替换。
11. **Android**：`GOOS=android GOARCH=arm64` 构建 + 测试二进制编译通过；
    `platform` 选择 termux 服务管理器。
12. **目录过期/重放**：过期清单拒绝启动；旧 sequence 拒绝。

### 14.4 e2e 升级演练（W-15 门槛）

`test/e2e/drill_test.go`（`//go:build e2e`）：

- 用测试密钥生成 catalog（fake 组件 v1.0.0 / v1.1.0），构建两个假二进制
  （打印版本、可选“启动即退出/健康失败”）。
- 节点根目录：`t.TempDir()` 下的 `bin/`、`etc/`、`service/`；假服务管理器用
  可执行脚本模拟 start/stop/status，状态写文件。
- `serve` 的 `executor.type=local`，`agent` 用真实二进制；断言 DB 与磁盘。
- 场景：happy、canary 失败、篡改、kill -9 恢复、保护节点、降级。
- 退出标准：`go test -tags=e2e ./test/e2e/...` 全绿，且不依赖外网/root/nexus。

### 14.5 CI 矩阵

| Job | Runner | 命令 | 门槛 |
|---|---|---|---|
| `linux` | ubuntu-latest | `go build ./...`、`go vet ./...`、`go test -race -count=1 ./...` | 必须全绿 |
| `linux-e2e` | ubuntu-latest | `go test -tags=e2e -count=1 ./test/e2e/...` | 必须全绿（W-15 起） |
| `windows` | windows-latest | `go build ./...`、`go vet ./...`、`go test -short -count=1 ./...` | 必须全绿 |
| `cross` | ubuntu-latest | `GOOS=windows GOARCH=amd64 go build ./...` + `go test -exec=true ./...`；`GOOS=android GOARCH=arm64 go build ./...` + `go test -exec=true ./...` | 必须通过 |
| `lint` | ubuntu-latest | `gofmt -l`（必须为空）、`go mod tidy` 无 diff | 必须通过 |

统一环境：`CGO_ENABLED=0`、`GOPROXY=https://goproxy.cn,direct`、Go 1.22+（本机 1.23）。

`scripts/cross-check.sh`（W-02 提供）：

```sh
set -eu
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -exec=true -count=1 ./...
CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=android GOARCH=arm64 go test -exec=true -count=1 ./...
```

> 说明：`-exec=true` 只编译测试二进制、不执行目标平台代码；Windows 的执行覆盖
> 由 `windows-latest` 原生 job 提供，Android 运行时（Termux）不在 CI 内，只保证编译。

### 14.6 测试工具

- `testutil.NewClock()`：可推进的假时钟，健康状态机/超时用例不 sleep。
- `testutil.FakeNode`：内存节点，注入故障脚本。
- `testutil.NewDB(t)`：临时目录 + 迁移 + 自动清理。
- `testutil.BuildFakeBinary(t, version, behavior)`：编译/复制假组件。
- `testutil.SignCatalog(t, priv, manifest)`：测试签名。

---

## 15. 决策复核（D1–D3）

### 15.1 D1：升级剧本声明式 YAML —— **维持**

- 维持“声明式 YAML”本身：剧本可评审、可 diff、可进 CI 静态校验（`playbook validate`
  是纯函数，不需要 serve/网络）。
- 增补约束：
  1. 严格字段（`yaml.KnownFields(true)`），未知字段报错，防止拼写错误静默生效。
  2. 不支持模板/变量/条件/循环；复杂场景拆多个剧本，避免演化成图灵完备 DSL。
  3. 剧本执行前编译为规范化 `Plan` 并固化 `plan_sha256`；执行期不再读 YAML，
     杜绝 TOCTOU。
  4. `exec` 健康检查只接受 argv 白名单，不接受 shell 字符串。
- 结论：**D1 不变，补充“严格解析 + 归一化 + 白名单”三条实现约束。**

### 15.2 D2：回滚判据 = 健康检查连续 N 次失败 —— **维持并细化**

- 维持“连续 N 次失败”作为**唯一的主判据**；`N` 默认 3，可配 `1..20`，
  写在剧本 `health.failureThreshold`，并在看板/审计中可见。
- 细化（不改变语义）：
  1. “失败”指检查**真实执行并失败**（连接错误/超时/状态码不符/退出码不符/版本不符）。
  2. 控制通道不可达 → 基础设施故障 → `paused` + `offline`，不回滚（回滚也发不出去）。
  3. `successThreshold`（默认 2）用于“确认健康”，一次成功清零失败计数。
  4. `verifyTimeout`（默认 5m）兜底抖动：未在预算内达到健康，等同判据触发。
  5. 触发后先回滚节点；批次/全局阈值（§6.2）决定是否扩大中止范围。
  6. 回滚失败 → `rollback_failed` → 暂停 + 隔离 + 告警，绝不重试掩盖。
- 结论：**D2 不变；本文把“N、失败定义、不可达边界、抖动兜底、回滚失败”写死，
  作为 W-12 的验收口径。**

### 15.3 D3：绝不自动升级管理端 —— **维持并强化**

- 定义“管理端”= 以下任一：
  1. `watchtower serve` 所在节点（由配置 `serve_node_id` 标记）；
  2. 节点清单中 `role=control-plane` 或 `labels.protected=true`；
  3. catalog 中 `component.protected=true`（默认 nexus 控制面、watchtower 自身）。
- 三层强制：
  1. **校验期**：selector 展开结果包含保护目标时，必须 `gates.confirmProtected: true`
     且创建请求携带 `confirm.protected=true` + `reason`；否则 `E_PROTECTED_TARGET`。
     `confirmProtected` 只表示“允许提交审批”，不是放行。
  2. **运行时**：rollout 必须是 `pending` 且存在 `approvals(scope=protected)` 记录；
     `approve` 时再次检查节点/组件保护位与审批记录，缺失 → `E_APPROVAL_REQUIRED`，
     事务回滚；`node_ops` 创建前做第三次检查。
  3. **审计**：审批记录 actor/reason/时间入 `approvals` + `audit_log`；
     保护目标的每一次操作都可追溯到人。
- 另外：`watchtower` 自身升级不在自动剧本范围内，必须走手工 runbook
  （停 serve → 替换 → 迁移 → 对账），且不提供“自升级”子命令。
- 结论：**D3 不变；本文把“管理端”从模糊概念变成可判定的三个条件 + 三层强制。**

### 15.4 对总览的评审发现

| # | 总览表述 | 发现 | 本文处理 |
|---|---|---|---|
| 1 | “W-01 设计（版本源/升级剧本/回滚判据）” | “版本源”只说了来源，没有格式/信任模型 | §3 定稿 JSON + Ed25519 + sequence + 过期 |
| 2 | “W-10 版本目录与签名校验” | 与 W-01 边界不清（设计 vs 实现） | W-01 定格式/信任/选择语义；W-10 实现拉取/缓存/CLI |
| 3 | “D2 连续 N 次失败” | N 未定，且未区分“检查失败”与“节点不可达” | 默认 N=3，明确不可达 → 暂停不回滚（§6.3） |
| 4 | “D3 绝不自动升级管理端” | “管理端”未定义 | 三个可判定条件 + 三层强制（§15.3） |
| 5 | “W-13 nexus exec 集成（Windows PowerShell/Unix 分支）” | 未说明 stdin/退出码/转义契约 | §7 定接口、转义、超时、错误分类 |
| 6 | “W-14 状态看板” | 未说明数据来源 | `node_events` 单事件源 + SSE + embed 看板 |
| 7 | “W-15 全网 e2e（假目标升级演练）” | 未给通过标准 | §14.3/§14.4 列 12 条验收用例 + 6 个 e2e 场景 |
| 8 | 总览未提节点发现 | MVP 手工清单是否够用未裁决 | MVP 手工 `nodes.json`；V2 `Discovery` 接口 |

---

## 16. 工作包映射与实现顺序

| 工作项 | 交付 | 依赖 | 验收 |
|---|---|---|---|
| W-01 | 本文 | — | 接口/schema/CI/D1-D3 可作骨架依据 |
| W-02 | `cmd/watchtower` + 包骨架 + config + 0001 迁移 + CI + `docs/PLATFORMS.md` | W-01 | `make build vet test` 过；`cross-check.sh` 过 |
| W-10 | catalog 拉取/验签/缓存 + `catalog` 子命令 | W-02 | 篡改/过期/重放用例全绿 |
| W-11 | agent 流水线 + 备份 + systemd/SCM/termux + journal | W-02 | 假节点/本机替换演练通过；回滚可恢复 |
| W-12 | 状态机 + 批次 + 健康 + 回滚 + 对账 | W-10/W-11 | 单测 + 集成用例 1–9 全绿 |
| W-13 | nexus exec 适配 + 转义 + 超时 + local 适配 | W-02 | 转义表驱动 + 传输错误分类测试 |
| W-14 | HTTP API + SSE + 看板 | W-12 | 端点契约测试；看板可完成一次演练 |
| W-15 | 假目标全网 e2e 演练 | W-11..W-14 | §14.4 六场景全绿，纳入 CI |

建议实现顺序：W-02 → W-10 → W-13（先有可测传输）→ W-11 → W-12 → W-14 → W-15。
理由：W-11 的 agent 需要 W-10 的制品契约；W-12 的编排需要可注入的 W-13；
W-14 只是 W-12 状态的投影，放后面避免接口反复。

---

## 17. 风险、未决问题与 W-01 验收

### 17.1 风险

| 风险 | 影响 | 缓解 |
|---|---|---|
| nexus exec 的 stdin/退出码语义与假设不符 | 计划传不过去/结果误判 | §7.2 两步落盘 fallback；W-13 先做传输冒烟 |
| Windows 杀软锁 exe | 替换失败/半升级 | 重试 + `.old` 保留 + 回滚；CI 原生跑假替换 |
| 健康检查误报（探测路径抖动） | 误回滚 | 连续 N + `verifyTimeout` + 区分不可达 |
| 备份含敏感配置 | 泄露 | 只备份清单声明的文件，目录 `0700`，日志只记路径/哈希 |
| 目录过期导致无法发布 | 交付阻塞 | 提前告警 + `max_age` 看板 + 离线签名流程 |
| 旧 agent 不认新 plan | 升级卡住 | `min_agent_version` + `E_AGENT_TOO_OLD` + 手工升级 agent |
| SQLite 单写者成为瓶颈 | 大规模节点推进慢 | 短事务 + 批量领取；MVP 规模（≤数千节点）足够 |
| 全量回滚被误开 | 爆炸半径扩大 | 默认 `batch`；`fleet` 需剧本显式 + 审批 |

### 17.2 未决问题（交协调者拍板）

1. **nexus exec 的真实 CLI 形态**：是否支持 stdin？若不支持，是否允许 watchtower
   在节点写临时 plan 文件（本文已给 fallback）？
2. **管理端范围**：`serve` 所在节点与 nexus 控制面是否都纳入默认保护？（本文默认是）
3. **非 semver 组件**（如 easytier 的日期/commit 版本）：是否允许 catalog 提供
   `version_key` 递增序号？本文 MVP 只支持 semver。
4. **OpenWrt/procd** 是否在阶段 1 必须支持？本文预留接口、返回
   `E_MANAGER_UNSUPPORTED`。
5. **是否允许自动全量回滚**（`rollback.scope: fleet`）？本文默认关闭，保留显式开关。
6. **制品托管**：对象存储 URL 是否长期稳定？是否需要内置镜像/离线包导入命令？

### 17.3 W-01 验收清单

- [x] 模块划分与 Go 接口草案（§2.2、§10）
- [x] 关键算法/协议裁决与理由（§7、§11）
- [x] 版本目录格式、签名、防重放、版本选择（§3）
- [x] 升级剧本 schema、语义、校验、示例（§4）
- [x] 回滚判据与三层回滚算法（§6.3、§6.5、§15.2）
- [x] SQLite schema、事务、不变量、保留策略（§9）
- [x] 测试策略 + windows/amd64 + android/arm64 三平台 CI 矩阵（§14）
- [x] D1–D3 复核与总览评审发现（§15）
- [x] 工作包映射、风险与未决问题（§16、§17）

**结论**：本文可作为 W-02 骨架与 W-10～W-15 的实现依据。实现阶段若发现与
nexus/Windows/Android 真实语义冲突，以真实语义为准，并在同一 PR 更新本文与
`docs/coordinator/00-overview.md` 的相关表述。
