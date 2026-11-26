# 基准报告 2026-11-25（local, not acceptance）

> **本报告全部数据来自开发机，不是 PRD §13/§23 验收结果。** 服务端与压测客户端在同一台机器；服务端用 `GOMAXPROCS=1`、`GOMEMLIMIT=900MiB` 限制，但这**不等于** 1 vCPU / 1 GiB Linux VPS：CPU 不同（Apple M5 Pro 单核远快于常见 VPS vCPU）、fsync 语义不同（见 §2）、没有 cgroup 内存上限、page cache 不受 1 GiB 限制、同机其他负载在运行。只能作为趋势与回归参考。目标环境验收方法见 `docs/PERFORMANCE_BUDGET.md` 与 `docs/GAME_PERFORMANCE_BUDGET.md`。

原始数据：`benchmarks/results/2026-11-25/`（每个场景一个 JSON；`driver_bench.txt` 为 `go test` 原始输出）。表格由 `benchmarks/cmd/gsreport` 从这些 JSON 生成。

## 1. 环境与方法

| 项 | 值 |
|---|---|
| CPU / 内存 | Apple M5 Pro，15 逻辑核，64 GiB（`env.json`） |
| OS / 文件系统 | macOS（Darwin 27.0.0 arm64），内置 SSD 上的 APFS 卷 |
| Go / SQLite | go1.27.4；modernc.org/sqlite v1.63.0（SQLite 3.54.1） |
| GoStack | commit `8036530`，`cmd/example`，`CGO_ENABLED=0 -trimpath` |
| 服务端 | `GOMAXPROCS=1 GOMEMLIMIT=900MiB`；配置 `benchmarks/config/bench.yaml`：WAL、`synchronous=FULL`、读连接 2、`http.max_concurrent=512`、日志 info/JSON 写文件、realtime 模块开启；`game.auth_rate_per_minute` 调高（所有请求来自同一 IP，否则埋点按 IP 限流会生效） |
| 压测端 | `gsload`，同机，GOMAXPROCS=15，开环恒定到达率；HTTP/1.1 keep-alive，无 TLS、无代理 |
| 数据集 | `gsseed` 固定种子 20261125：10 万玩家/会话，100 万榜单行（10 个周赛季），每玩家 8 KiB + 1 KiB 存档；种子库 1.62 GB，用时 57 s（`seed.json`） |
| 时长 | 目标速率：预热 30 s + 稳态 90 s；饱和搜索：每步预热 5 s + 稳态 15 s，×1.5 递增；长连接保持 120 s（HTTP 90 s）。PRD 要求的 2 min 预热 + 10 min 稳态、24 h、30 min 长连接**未执行** |
| 同机负载 | 运行期间 1 分钟 load average 3.9–32.5（均值 18.5），另一进程长期占用约 9–11 核（`host_load.txt`）。尾延迟（P99 约 4 ms）很可能部分来自这一干扰 |

延迟口径：修正延迟 = 完成时刻 − **计划**发送时刻（含客户端调度误差，已用"粗睡眠 + 自旋"压到 P99 ≈1 ms 以内，见 JSON 的 `client_schedule_lag`）；服务延迟 = 完成时刻 − 实际发送时刻。预算按修正延迟判定。错误率不含预期业务拒绝（本次为 0 次）。

## 2. fsync 探针（`fsync.json`）

| 屏障 | P50 | P99 | max |
|---|---|---|---|
| `fsync(2)`（SQLite FULL 在 macOS 上默认使用） | 0.023 ms | 0.040 ms | 0.333 ms |
| `F_FULLFSYNC`（Go `File.Sync`，真正刷新磁盘缓存） | 3.02 ms | 5.70 ms | 14.0 ms |

macOS 的 `fsync(2)` 不刷新磁盘写缓存，所以**本机所有 FULL 写场景的延迟和饱和点都严重偏乐观**。Linux 上 `fsync` 会刷新设备缓存，云盘常见 0.5–5 ms；目标机上 FULL 写的结论必须重新测量。驱动基准中开启 `fullfsync=1` 时单行写事务约 3.4–4.5 ms（§5），可作为"每事务一次真实刷盘"的量级参考：串行单写连接下上限约 220–300 事务/s，仍高于 PRD 的 100 RPS FULL 写目标，但余量远小于本机饱和数字所示。

## 3. 与 PRD 目标对比（local, not acceptance）

### 3.1 目标速率

| 场景 | PRD 目标 | 施加/完成 RPS | 预算分位实测 | P50 | P99 | P99.9 | max | 服务延迟 P99 | 错误率 | 服务端 RSS 峰值 MiB | 服务端 CPU | 本机判定 |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| memory | §13 内存 API 1000 RPS P99≤30ms | 1000 / 1000.0 | 4.08 ms | 0.19 | 4.08 | 6.78 | 14.4 | 3.87 | 0.0000% | 27 | 9% | 通过 |
| config_player | §23 配置与玩家读取 300 RPS P95≤30ms | 300 / 300.0 | 2.48 ms | 0.36 | 4.16 | 6.78 | 10.0 | 3.77 | 0.0000% | 37 | 7% | 通过 |
| pointread | §13 索引点查 500 RPS P99≤50ms | 500 / 500.0 | 4.32 ms | 0.34 | 4.32 | 7.55 | 12.8 | 4.00 | 0.0000% | 49 | 11% | 通过 |
| mixed9010 | §13 90/10 混合 300 RPS P99≤100ms | 300 / 300.0 | 1.12 ms | 0.28 | 1.12 | 2.83 | 6.6 | 1.09 | 0.0000% | 50 | 9% | 通过 |
| fullwrite | §13 FULL 同步写 100 RPS P99≤150ms | 100 / 100.0 | 4.51 ms | 0.83 | 4.51 | 8.32 | 13.7 | 4.32 | 0.0000% | 50 | 8% | 通过（fsync 偏乐观） |
| board | §23 Top 100 榜单 200 RPS P95≤20ms | 200 / 200.0 | 0.66 ms | 0.36 | 0.95 | 2.94 | 11.0 | 0.90 | 0.0000% | 50 | 7% | 通过 |
| save8k | §23 8KiB 存档写入 50 RPS P95≤50ms | 50 / 50.0 | 2.00 ms | 1.03 | 4.06 | 9.21 | 13.5 | 3.62 | 0.0000% | 50 | 5% | 通过（fsync 偏乐观） |
| economy | §23 经济事务 FULL 50 RPS P99≤150ms | 50 / 50.0 | 7.29 ms | 0.97 | 7.29 | 11.33 | 13.7 | 6.43 | 0.0000% | 50 | 4% | 通过（fsync 偏乐观） |
| gamemix | §23 混合负载 200 RPS P99≤150ms | 200 / 200.0 | 5.60 ms | 0.45 | 5.60 | 10.37 | 36.1 | 4.89 | 0.0000% | 62 | 8% | 通过 |

"服务端 CPU" 为稳态内服务进程 CPU 秒 / 墙钟秒（100% = 一个核）。所有场景在同一服务进程中依次运行，RSS 是累计的。

### 3.2 内存与长连接

| PRD 项 | 目标 | 本机观测 |
|---|---|---|
| 空载应用 RSS | ≤64 MiB | 启动就绪后 5 s：20.0–20.3 MiB（3 次启动，`server_idle_*.json`） |
| 稳态应用 RSS | ≤256 MiB | `gamemix` 200 RPS 期间峰值 62 MiB；饱和阶段（过载）累计峰值 214 MiB；过载诊断中 162 MiB |
| 全机内存 ≤768 MiB | — | **无法在本机测量**（64 GiB 主机，无 cgroup） |
| 3000 空闲长连接 | 保持 30 min | 3000 个已认证 WebSocket 全部建立并保持 **120 s**（非 30 min），0 断开；服务端 RSS 峰值 141 MiB，CPU 0.9% |
| 活跃长连接 | 3000 连接、每 30 s 一条消息 | 3000 连接 120 s，12,319 条 ping→pong，RTT P99 2.06 ms，0 错误；RSS 峰值 152 MiB |
| 空闲 HTTP keep-alive | — | 3000 连接空闲 90 s 后 3000 条仍可复用；RSS 峰值 176 MiB（服务端 `IdleTimeout` 为 120 s） |
| 正常负载错误率 | <0.1% | 目标速率下全部 0 |
| 过载 | 有界内存、明确 429/503、卸载后恢复 | 见 §3.3；过载时出现 503 `overloaded`，但也出现大量连接被重置（不是明确的 503）；卸载后 200 RPS 立即恢复（`diag_recovery_gamemix.json`：0 错误，P99 2.0 ms） |

经济正确性（`verify_economy.json`，全部运行结束后）：`reward_claims` = 账本奖励行 = 账本 coin 合计 = 钱包 coin 合计 = 287,111，重复领取槽位 0；`economy` 目标运行中 120 次 Idempotency-Key 重放全部返回同一 `claim_id` 且带 `Idempotent-Replayed: true`，0 次不一致。`game reconcile`（逐玩家对账）在该数据量下 8.5 min 未完成，已中止，见 §4。

### 3.3 饱和搜索

| 场景 | 最高通过速率 RPS | 首个失败步 RPS | 失败步实测 | 失败原因 | 失败步错误类型 | 失败步服务端 RSS 峰值 MiB / CPU |
|---|---|---|---|---|---|---|
| memory | ≥17086（到达 20000 上限前未失败） | - | - | - | - | - |
| config_player | 11533 | 17300 | P95 1220.6 ms | p95 > 30ms; 错误率 24.0% | transport×62356 | 197 / 92% |
| pointread | 8543 | 12814 | P99 3178.5 ms | p99 > 50ms; 错误率 21.2% | transport×40743 | 211 / 91% |
| mixed9010 | 5126 | 7689 | P99 1441.8 ms | p99 > 100ms; 错误率 0.55% | transport×631 | 212 / 87% |
| fullwrite | 2563 | 3844 | P99 4784.1 ms | p99 > 150ms; 错误率 34.5% | transport×18300, 503 overloaded×1609 | 212 / 77% |
| board | 3417 | 5126 | P95 6.1 ms | 错误率 0.13% | transport×102 | 212 / 83% |
| save8k | 1922 | 2883 | P95 1966.1 ms | p95 > 50ms; 错误率 29.1% | transport×12600 | 212 / 82% |
| economy | 1922 | 2883 | P99 3129.3 ms | p99 > 150ms; 错误率 13.2% | 503 overloaded×2382, transport×3327 | 213 / 78% |
| gamemix | 3417 | 5126 | P99 602.1 ms | p99 > 150ms; 错误率 1.27% | transport×165, 503 overloaded×808 | 214 / 85% |

步长 ×1.5，所以真实饱和点在"最高通过"与"首个失败"之间。写场景的饱和点受 macOS `fsync` 偏乐观影响最大，不能外推到 Linux。

## 4. 观察到的瓶颈与问题

1. **单核 CPU 是读场景的上限**：失败步服务端 CPU 达 77–92%（GOMAXPROCS=1）。memory 场景在 17k RPS 仍通过，说明 HTTP 栈本身不是首要瓶颈；带会话查找的读（`config_player`、`pointread`）在 8.5k–11.5k RPS 饱和。每请求 info 级访问日志（JSON 写文件）计入了这部分 CPU。
2. **过载时连接被重置，而不是全部返回 503**：失败步的 transport 错误样本为 `connect: connection reset by peer`（`diag_overload_gamemix.json` 的 `error_samples`）。开环压测在过载时不断新建连接，macOS `kern.ipc.somaxconn=128` 的 accept 队列溢出；同时 `http.max_concurrent=512` 的并发闸门返回了明确的 503。PRD 要求"明确 429/503"：应用层闸门满足，但 TCP 层在建连洪峰下仍会重置。Linux 上 `somaxconn` 默认 4096，需在目标机复测；客户端连接池复用（SDK）可减轻该现象。
3. **写场景的饱和点偏乐观**：见 §2；目标机必须重测 `fullwrite`/`save8k`/`economy`。ADR-0002（串行短事务、未实现组提交）的触发条件"FULL 写达不到 100 RPS / P99 ≤150 ms"在本机未触发，但本机数据不能作为不需要组提交的证据。
4. **磁盘增长**：运行结束时 `app.db` 从 1.62 GB 增至 6.81 GB。其中 `idempotency_records` 637,163 行、响应体合计 1.84 GB（存档 PUT 的幂等响应包含完整 8 KiB payload，TTL 72 h），`save_revisions` 350,052 行、1.76 GB（`save_history` 10）。按 PRD 的 50 RPS 8 KiB 存档写持续 72 h 估算，幂等记录约 107 GB——在 1C1G 机器的本地盘上不可接受。需要在目标机上测量并评估。**已修复（本报告之后）**：存档 PUT 响应与幂等记录不再包含 payload（仅服务端合并时回传），幂等记录大小与存档体积无关；本数据集需重跑以得到新的磁盘增长数字。
5. **`game reconcile` 在 10 万玩家规模下不可用**：`EXPLAIN QUERY PLAN` 显示 `wallet_balances` 与物化 CTE 的 FULL OUTER JOIN 为嵌套全表扫描（约 10 万 × 10 万次比较），运行 8.5 min（96% CPU）未完成后中止（`verify_reconcile_note.txt`）。全局不变式已用 `gsseed -verify` 核对，但逐玩家余额对账在本次未得到验证。**已修复（本报告之后）**：对账改为"账本分组求和按主键关联余额 + 无账本的非零余额反连接"，`TestReconcileMismatchKindsAndScale` 中 2 万玩家从约 130 s 降到约 0.08 s（SQLite，本机），三类差异均能检出；10 万玩家数据集上需重跑确认。
6. **榜单**：Top-100（当前赛季 10 万行，表 100 万行）在 200 RPS 时 P95 0.66 ms，3417 RPS 仍通过；"本人名次"计数（PRD 评审 D5）不在本场景中，未测。

## 5. 驱动对比（ADR-0001）

`go test -tags sqlite_fts5 ./driver -bench . -benchmem -count 5 -cpu 1,4`，汇总自 `driver_bench.txt`（min / median / max，ns/op；spread = (max−min)/median）：

| benchmark | runs | ns/op min | ns/op median | ns/op max | spread | B/op | allocs/op |
|---|---|---|---|---|---|---|---|
| WriteFULL/modernc | 5 | 98732 | 115094 | 135646 | 32.1% | 807 | 22 |
| WriteFULL/modernc-4 | 5 | 79587 | 104421 | 118178 | 37.0% | 807 | 22 |
| WriteFULL/mattn | 5 | 78830 | 99246 | 108329 | 29.7% | 943 | 28 |
| WriteFULL/mattn-4 | 5 | 76855 | 88835 | 131868 | 61.9% | 943 | 28 |
| WriteFULL/modernc/fullfsync | 5 | 3510365 | 4241329 | 4458563 | 22.4% | 776 | 20 |
| WriteFULL/modernc/fullfsync-4 | 5 | 3323316 | 3360022 | 3880323 | 16.6% | 787 | 20 |
| WriteFULL/mattn/fullfsync | 5 | 3330155 | 3450577 | 3504906 | 5.1% | 927 | 26 |
| WriteFULL/mattn/fullfsync-4 | 5 | 3251744 | 4471621 | 5061019 | 40.5% | 925 | 26 |
| BatchInsert1000/modernc | 5 | 5498897 | 5724057 | 6011413 | 9.0% | 328706 | 13010 |
| BatchInsert1000/modernc-4 | 5 | 5653423 | 10094008 | 12664325 | 69.5% | 328737 | 13007 |
| BatchInsert1000/mattn | 5 | 5796020 | 6578676 | 9147042 | 50.9% | 288879 | 11017 |
| BatchInsert1000/mattn-4 | 5 | 4774608 | 5976162 | 8324288 | 59.4% | 288949 | 11018 |
| PointRead4/modernc | 5 | 5522 | 5914 | 6228 | 11.9% | 2784 | 25 |
| PointRead4/modernc-4 | 5 | 4426 | 4472 | 4506 | 1.8% | 2784 | 25 |
| PointRead4/mattn | 5 | 3550 | 3730 | 3852 | 8.1% | 2623 | 17 |
| PointRead4/mattn-4 | 5 | 3489 | 3674 | 5396 | 51.9% | 2624 | 17 |

- 写事务与批量插入：区间大面积重叠，spread 高（同机干扰），**无可区分差异**。
- 主键点查：mattn 快约 35–40%（约 2 µs/次），allocs 17 vs 25。
- FTS5：modernc 默认可用；mattn 需 `-tags sqlite_fts5`（`driver_features.txt`）。两者都捆绑 SQLite 3.54.1。
- 二进制（`driver_size.txt`，最小程序）：darwin/arm64 strip 后 modernc 6.45 MB、mattn 3.77 MB；modernc linux/amd64 6.65 MB、linux/arm64 6.49 MB（`CGO_ENABLED=0`）；mattn 在本机交叉编译 linux **失败**（无 Linux C 工具链）。
- 许可证核对见 ADR-0001。结论：ADR-0001 **保持暂定**，缺 Linux 1C1G 上的整机对比。

## 8. Linux cgroup 1C1G 近似（2026-11-25，共享云主机，**近似，不是正式 A10 验收**）

**环境**：腾讯云新加坡，Ubuntu 24.04.4、Linux 6.8、x86_64（AMD EPYC 9754），主机 2 vCPU / 3.6 GiB，ext4 云盘；主机上同时运行其他服务（负载基线 0.1）。GoStack 服务以 systemd 临时单元运行，`CPUQuota=100%`、`MemoryMax=1G`、`GOMAXPROCS=1`、`GOMEMLIMIT=900MiB`（cgroup 模拟 1 vCPU / 1 GiB）；压测客户端在同机另一个 cgroup。数据集同 §23：10 万玩家、100 万榜单行、8 KiB 存档（库 1.62 GB）。每场景预热 15 s + 稳态 60 s（短于 PRD 的 2 min + 10 min），开环恒定到达率，PRD 目标速率，未做饱和搜索。脚本：`benchmarks/scripts/run_linux_cgroup.sh`；原始结果：`benchmarks/results/2026-11-25-linux-cgroup/`。

**fsync（真实云盘）**：p50 1.6 ms、p99 3.3 ms、p999 5.5 ms（macOS 本机 `fsync` 只有 0.02 ms 且不落盘，§2 的写场景数字因此偏乐观；本节是真实持久化）。

| 场景 | PRD 目标 | 实测 | 结果 |
|---|---|---|---|
| memory | 1000 RPS，P99 ≤30 ms | P99 5.5 ms（客户端 1 核）；客户端限 0.7 核时 32.3 ms | 通过（见注） |
| config_player | 300 RPS，P95 ≤30 ms | P95 1.0 ms | 通过 |
| pointread | 500 RPS，P99 ≤50 ms | P99 10.7 ms（客户端 1 核）；客户端限 0.7 核时 46.8 ms | 通过（见注） |
| mixed9010 | 300 RPS，P99 ≤100 ms | P99 6.8 ms | 通过 |
| fullwrite（FULL 同步） | 100 RPS，P99 ≤150 ms | P99 8.9 ms | 通过 |
| board Top-100 | 200 RPS，P95 ≤20 ms | P95 1.3 ms | 通过 |
| save8k | 50 RPS，P95 ≤50 ms | P95 5.7 ms | 通过 |
| economy | 50 RPS，P99 ≤150 ms | P99 8.9 ms | 通过 |
| gamemix | 200 RPS，P99 ≤150 ms | P99 6.2 ms | 通过 |

所有场景错误率 0。注：首轮客户端被限制在 0.7 核，1000 RPS 时客户端自身被 CFS 节流（调度滞后 p99 约 28 ms，服务端 CPU 只用 12%），memory 的 P99 因此记为 32.3 ms；把客户端放宽到 1 核重跑 memory 与 pointread 后，客户端滞后 p99 < 0.6 ms，P99 分别为 5.5 ms 与 10.7 ms。两轮原始结果都保留（`target_*_client1cpu.json` 为重跑）。

**内存与长连接**：空载 RSS 18 MiB；各目标场景服务端 RSS 峰值 24–50 MiB，CPU 利用率 12–32%（cgroup 1 核内）。3000 个 WebSocket 空闲连接保持 120 s：RSS 144 MiB；3000 个活跃连接（每 30 s 一条消息）120 s：RSS 157 MiB；3000 个 HTTP keep-alive 空闲 60 s：RSS 181 MiB。均远低于 `MemoryMax=1G`，无断开、无 OOM。

**正确性**：运行后经济核对：领奖 8006 = 账本奖励行 8006 = 账本 coin 合计 = 钱包合计，重复领取 0；`game reconcile` 在 10 万玩家库上完成，0 差异（§4 中对账在该规模跑不完的问题已修复）。

**与 PRD 正式验收的差距**：cgroup 模拟而非真实 1C1G 机器（无独立的 page cache 与内核开销隔离；`MemoryMax` 计入页缓存）；压测客户端与服务同机；稳态 60 s 而非 10 min，未做 24 h 稳定性与 30 min 长连接保持；无 TLS/反向代理；共享主机上有其他负载。

## 9. 通用（非游戏）场景套件（方法；Linux 结果见 §11）

§3/§8 的场景全部走 GameKit 端点（PRD §13 的通用预算也是用游戏端点测的）。通用套件改用核心模块与 WebKit/AgentKit 端点，本节只描述方法，**尚无 Linux 数据**；本机冒烟只证明工具可运行，不作为结果提交。

- **服务**：`benchmarks/cmd/gsapp`（与 `cmd/example` 相同的 `app.Main`，另注册一个无外部 IO 的 3 步工作流 `bench.three_steps`），配置 `benchmarks/config/bench-general.yaml`：`kits: [web, agent]`、`billing.enabled`、`auth.web.enabled`、`synchronous: FULL`、`queue.workers 2`、`queue.poll_interval 500ms`（默认）、`auth.web.max_concurrent_hashes 2`（默认）、Argon2id `m=19 MiB, t=2, p=1`（`modules/webauth` 编译期参数）。与生产配置的偏差：登录的每 IP/每账户限流调高（压测只有一个 IP、复用 1000 个账户；被测的是 Argon2id 成本而非限流器），`idle_timeout = session_ttl`（预置会话在运行中不触发空闲时钟刷新写）。
- **数据集**（`gsseed -dataset general`，固定种子 20261125，可复现）：10 个计费租户 × 1000 个账户（各有一把 `billing` API key），WebKit 租户 `default` 的 1000 个付款账户与 1 把 `billing web agent` key；1000 个 webauth 用户（均为编辑，各一个预置会话；口令哈希由真实 signup 路径生成一次后复用）；10 个站点 × 1000 篇已发布文章（正文 2 KiB），另有空站点 `bench-edit` 承接编辑写入。账户与页面经 `billing.Service` / `web.Kit` 的 Go API 写入；API key、会话等需要可推导密钥的行直接插入。种子数据在 macOS 上约 4 s、64 MiB。密钥可由种子推导，只能用于一次性压测库。
- **场景**（`gsload -list`；"候选，非 PRD"表示 PRD 没有该数值，目标是候选值）：

| 场景 | 端点组合 | 目标速率 | 预算 | 预算来源 |
|---|---|---|---|---|
| core_apikey_read | `GET /v1/billing/accounts/{id}`（API key 校验 + 主键读） | 500 RPS | P99 ≤50 ms | PRD §13 索引点查 |
| core_session_me | `GET /v1/auth/me`（会话 cookie） | 500 RPS | P99 ≤50 ms | PRD §13 索引点查 |
| core_billing_full | 50% debit（Idempotency-Key，2% 重放核对同一 entry）/ 50% reserve+settle（2 请求、2 次 FULL 提交） | 100 操作/s | P99 ≤150 ms | PRD §13 FULL 同步写（速率按操作计） |
| core_login | `POST /v1/auth/login`（Argon2id 校验 + FULL 插会话） | 10 RPS；另做饱和搜索（×1.25 步进） | P99 ≤500 ms | 候选，非 PRD；关注点是单核可持续登录速率 |
| web_public_page | 匿名 `GET /v1/web/public/{site}/pages/{slug}`，无 If-None-Match | 500 RPS | P99 ≤50 ms | PRD §13 索引点查 |
| web_public_304 | 同上，带已知 ETag → 304（100 篇热点页 × 10 站点，启动前预取 ETag；服务端仍读库并哈希） | 500 RPS | P99 ≤50 ms | PRD §13 索引点查 |
| web_sitemap | `GET .../sitemap.xml`（每站 1000 URL） | 20 RPS | P99 ≤200 ms | 候选，非 PRD |
| web_editor_write | 编辑会话（cookie + CSRF）创建页面 + 发布（2 请求、2 次 FULL 提交） | 50 操作/s | P99 ≤150 ms | PRD §13 FULL 同步写的 P99 限值；速率为候选 |
| web_order_pay | API key 下单（Idempotency-Key）+ pay（billing reserve/settle + 状态迁移，约 5 次 FULL 提交） | 20 操作/s | P99 ≤300 ms | 候选，非 PRD |
| agent_runs | `POST /v1/agent/runs`（Idempotency-Key，2% 重放核对同一 run）；负载结束后排空并按服务端 `finished_at - created_at` 统计端到端 | 10 runs/s；另做饱和搜索 | HTTP 创建 P99 ≤150 ms；端到端 P95 ≤2 s | 创建：PRD §13 FULL 同步写；端到端：候选，非 PRD |
| saas_mix | 读 80%（账户 20、me 20、公开页 25、304 10、sitemap 5）/ 写 20%（debit 8、reserve+settle 4、编辑写 3、下单+支付 5） | 200 RPS | P99 ≤150 ms | 候选，非 PRD |

- **测量口径**：与游戏场景相同（开环、修正延迟、错误率不含预期业务拒绝、完成速率 <95% 判失败）。多请求操作（reserve+settle、编辑写、下单+支付）的延迟是整个操作的延迟。agent_runs 额外输出 `extra.agent`：201 创建数、稳态运行数、丢失/未成功/重复数（按本次输入 tag 列出全部运行，与客户端记录的 run id 集合比对）、排空耗时、端到端分位、完成吞吐（runs/s）；任何丢失或重复都判失败。端到端包含最长一个 `queue.poll_interval`（500 ms）的轮询等待。
- **运行后核对**（`gsseed -dataset general -verify`，停服后执行，失败时退出码非 0）：`billing.Service.Reconcile` 全租户 0 差异；每个 paid 订单恰有一条金额相同的 settle 账本行，未付订单无 settle，无孤立 settle；所有 agent 运行为终态且 succeeded，每个成功运行恰有 3 个成功步骤，无未完成的 `agent.run` 任务、无 dead 任务；同时输出全部运行的端到端分位与编辑写入的页面数。已用篡改副本验证它能报出账户余额差异、未付订单有 settle 与非终态运行。
- **运行**：`SUITE=general benchmarks/scripts/run_linux_cgroup.sh`（服务端 cgroup 1C1G 近似，非交互，退出时停止服务单元；目录需含 `gsapp` 与 `bench-general.yaml`）；本机 `SUITE=general benchmarks/scripts/run_local.sh`。两个脚本默认 `SUITE=all`（先游戏后通用）。`gsreport` 会输出通用场景行、`core_login`/`agent_runs` 饱和行和 AgentKit 端到端表。
- **局限**：所有通用场景共用一个启用 web+agent 的服务进程（核心场景运行时 kit 空闲，但 2 个队列 worker 仍在轮询）；登录饱和点取决于 CPU 型号与 Argon2id 参数，必须在目标 CPU 上测；agent 端到端从服务端时间戳计算，不含客户端轮询；Linux 结果尚未产生，§8 的结论不覆盖这些场景。

## 10. MaaS 与 SaaS 套件（方法；Linux 结果见 §11）

本节只描述方法，**尚无 Linux 数据**；本机冒烟只证明工具可运行，不作为结果提交。两个套件的服务端都是 `cmd/example`，配置分别为 `benchmarks/config/bench-maas.yaml`（`kits: [maas]`）和 `bench-saas.yaml`（`kits: [saas]`），均为 `synchronous: FULL`、队列 2 个 worker。

**MaaS**

- **假上游** `benchmarks/cmd/gsupstream`：OpenAI 兼容，不属于被测系统。非流式响应在 `-latency`（默认 50 ms）后返回固定 1 KiB 内容和 usage（50/200 token）；流式响应按 `-chunks × -chunk-interval`（默认 20 × 50 ms）推送，然后按网关要求附带 usage chunk 和 `[DONE]`。上游模型 `long` 用于长流（默认 600 × 100 ms = 60 s）。Linux 运行时它有自己的 systemd 单元，不在服务端 cgroup 内（`UPSTREAM_CPU_QUOTA`，默认 100%），但与压测客户端共用宿主机其余 CPU，这一 CPU 竞争会进入测得的延迟。
- **数据集**（`gsseed -dataset maas`）：10 个租户，每个租户一把只有 `maas` scope 的 key 和一个预付的 `maas-USD` 账户。价格设为每次请求约 1 个最小货币单位，余额不会耗尽。
- **与生产配置的偏差**：调高 `maas.rate_per_minute`（1e6，校验上限）、`max_concurrent_per_tenant`（1000）和 `http.max_concurrent`（1024），使限流和并发上限不参与测量。
- **测量口径**：网关开销 = 客户端修正延迟 − 上游配置时间。上游实际耗时会略长于配置值（定时器误差），这部分会计入开销，因此结果偏保守。
- **运行后核对**（`gsseed -dataset maas -verify`，停服后执行）：billing 全租户对账 0 差异；没有 `pending`/`reconciling` 用量行；没有 `billing_state` 为 reserved/uncertain/error 的行；每个租户已结算用量的 `cost` 之和等于该租户 `maas-USD` 的 settle 账本合计；没有处于 reserved/reconciling 的预留。

| 场景 | 端点组合 | 速率 | 预算 | 预算来源 |
|---|---|---|---|---|
| maas_models | `GET /v1/models`（key 校验 + 内存目录） | 500 RPS | P99 ≤50 ms | PRD §13 索引点查 |
| maas_chat | 非流式 chat：预留、用量行、结算、收尾，共 4 次 FULL 提交 | 50 RPS | P99 ≤ 上游 50 ms + 50 ms | 候选，非 PRD（网关开销 P99 ≤50 ms） |
| maas_stream | 流式 chat，20 × 50 ms，读到 `[DONE]`；延迟按整条流计 | 20 RPS | P99 ≤ 上游 1000 ms + 50 ms | 候选，非 PRD |
| maas_streams | 200 条并发长流（每秒新开 50 条，每条 60 s），全部须以 `[DONE]` 结束 | 200 条并发 | 0 错误，服务端 RSS 峰值 ≤256 MiB | RSS 数值借用 PRD §13"稳态应用 RSS ≤256 MiB"，用于该负载属候选判定 |

**SaaS**

- **数据集**（`gsseed -dataset saas`，固定种子）：
  - 5000 个 webauth 用户，每人一个预置会话。
  - 1000 个组织：用户 i 为 owner，另外 4 名成员经 `CreateInvite`/`AcceptInvite` 加入；订阅 `pro`，余额充足。
  - 另有 2000 个组织订阅 `bench-renew`。订阅时 Kit 的时钟设为一个月零一天前，因此服务启动时它们的续费任务已经到期。
- **测量口径**：组织 id 是随机生成的，gsload 启动时用各 owner 的会话调用 `GET /v1/orgs` 解析。邀请序号保存在 `-state` 文件中，跨进程不会重复邀请同一用户。
- **运行后核对**（`gsseed -dataset saas -verify`）：billing 对账 0 差异；每个订阅的扣款行恰好是 `saas-sub:<id>:1..period_n` 各一条；2000 个续费订阅都只续费一次，续费扣款行数等于续费数；没有到期未续的订阅；每个组织至少一名 owner；没有 dead 任务。

| 场景 | 端点组合 | 速率 | 预算 | 预算来源 |
|---|---|---|---|---|
| saas_reads | 会话读：entitlements 40 / members 30 / subscription 30 | 500 RPS | P99 ≤50 ms | PRD §13 索引点查 |
| saas_writes | 50% 邀请创建 + 接受（2 请求、2 次 FULL 提交）/ 50% 成员角色变更 | 50 操作/s | P99 ≤150 ms | PRD §13 FULL 同步写的 P99 限值；速率为候选 |
| saas_renewals | 服务启动后由 jobs worker 续费 2000 个到期订阅；`gsseed -wait-renewals` 只读等待，按续费扣款的账本时间戳（首条到末条）计算续费/s | — | 全部完成且不少于 50 次/s | 候选，非 PRD |

**运行**

- Linux：`SUITE=maas|saas benchmarks/scripts/run_linux_cgroup.sh`（`SUITE=all` 依次运行全部套件）。
- 本机：`SUITE=maas|saas benchmarks/scripts/run_local.sh`。
- `gsreport` 会输出这些场景的行，另加 MaaS 网关开销表、并发长流表和续费吞吐表。

**局限**

- 假上游与压测客户端同机。
- 续费吞吐测量包含服务启动后第一个轮询间隔，且只覆盖余额充足的路径（不覆盖 `past_due` 重试）。
- 并发长流只观察 200 条，没有搜索上限。
- MaaS 只覆盖 chat；embeddings、断连计费路径、上游故障路径未压测。

## 11. 非游戏套件 Linux cgroup 1C1G 近似结果（2026-11-26，**近似，不是正式 A10 验收**）

环境与 §8 相同（同一台共享云主机，2 vCPU AMD EPYC 9754，ext4 云盘；服务端 `CPUQuota=100%`、`MemoryMax=1G`、`GOMAXPROCS=1`、`GOMEMLIMIT=900MiB`；客户端同机另一 cgroup，1 核）。fsync p50 1.6 ms、p99 3.6 ms。每场景预热 15 s + 稳态 60 s。GoStack commit `2f1eedf`。脚本：`SUITE=general|maas|saas benchmarks/scripts/run_linux_cgroup.sh`；原始结果：`benchmarks/results/2026-11-26-linux-cgroup-nongame/{general,maas,saas}/`（主机健康日志含该主机其他服务名称，未提交）。表格由 `gsreport` 生成后摘录。"候选"表示 PRD 没有对应数字、由本仓库提出的目标。

| 场景 | 目标（来源） | 实测 | 服务端 RSS 峰值 / CPU | 结果 |
|---|---|---|---|---|
| core_apikey_read | 500 RPS，P99 ≤50 ms（§13 点查） | P99 6.3 ms | 28 MiB / 17% | 通过 |
| core_session_me | 500 RPS，P99 ≤50 ms（§13 点查） | P99 8.4 ms | 29 MiB / 20% | 通过 |
| core_billing_full | 100 RPS，P99 ≤150 ms（§13 FULL 写） | P99 19.6 ms | 35 MiB / 20% | 通过 |
| core_login（Argon2id m=19 MiB,t=2） | 10 RPS，P99 ≤500 ms（候选） | P99 39.9 ms | 73 MiB / 27% | 通过 |
| web_public_page | 500 RPS，P99 ≤50 ms（§13 点查） | P99 7.4 ms | 50 MiB / 28% | 通过 |
| web_public_304 | 500 RPS，P99 ≤50 ms（§13 点查） | P99 6.4 ms | 50 MiB / 30% | 通过 |
| web_sitemap（1000 URL） | 20 RPS，P99 ≤200 ms（候选） | P99 33.0 ms | 51 MiB / 42% | 通过 |
| web_editor_write（创建 + 发布） | 50 次/s，P99 ≤150 ms（§13 FULL 限值） | P99 15.3 ms | 36 MiB / 13% | 通过 |
| web_order_pay（下单 + 支付） | 20 次/s，P99 ≤300 ms（候选） | P99 25.7 ms | 36 MiB / 8% | 通过 |
| agent_runs（HTTP 创建） | 10 RPS，P99 ≤150 ms（§13 FULL） | P99 10.7 ms；端到端 P50/P95 266/489 ms（候选 P95 ≤2 s） | 36 MiB / 5% | 通过 |
| saas_mix（读 80 / 写 20） | 200 RPS，P99 ≤150 ms（候选） | P99 107.5 ms，P99.9 254 ms，max 533 ms | 51 MiB / 45% | 通过（尾部偏高，见下） |
| maas_models | 500 RPS，P99 ≤50 ms（§13 点查） | P99 5.8 ms | 23 MiB / 15% | 通过 |
| maas_chat（上游 50 ms） | 50 RPS，网关开销 P99 ≤50 ms（候选） | 开销 P50/P99 18.1/31.4 ms | 32 MiB / 17% | 通过 |
| maas_stream（上游 20×50 ms） | 20 RPS，网关开销 P99 ≤50 ms（候选） | 开销 P50/P99 24.0/40.4 ms | 34 MiB / 10% | 通过 |
| maas 并发长流 | 200 条 60 s 流同时在线，0 错误，RSS ≤256 MiB（候选） | 200/200 完成，0 错误 | 52 MiB / 11% | 通过 |
| saas_reads | 500 RPS，P99 ≤50 ms（§13 点查） | P99 7.3 ms | 44 MiB / 28% | 通过 |
| saas_writes（邀请 + 接受 / 改角色） | 50 次/s，P99 ≤150 ms（§13 FULL 限值） | P99 12.2 ms | 43 MiB / 10% | 通过 |
| saas_renewals | 2000 个到期订阅全部续费，≥50 次/s（候选） | 2000/2000，16.6 s，121 次/s | — | 通过 |

所有场景错误率 0。

**饱和点（1 核）**：
- 登录：最高通过 30 RPS；37 RPS 时 P99 2.3 s、CPU 90%。Argon2id 是 1C1G 上登录容量的硬上限：峰值登录高于约 30 次/s 需要更多 CPU 或更低的哈希参数（参数是安全取舍，不应为压测下调）。
- AgentKit：最高通过 34 runs/s；51 runs/s 时 HTTP 创建 P99 仍只有 22 ms，但端到端 P95 7.3 s，瓶颈是 2 个队列 worker + 500 ms 轮询，而不是 CPU（25%）。

**运行后核对（全部 ok）**：
- general：billing 对账 0 差异；2291 个已支付订单每个恰好一次结算；3957 个 run 全部 succeeded 且各 3 步；4221 个编辑页面全部发布；无 dead 任务。
- maas：billing 对账 0 差异；用量行全部 succeeded/settled，无 pending/reconciling；每租户用量费用 = 账本结算；无未关闭预留。
- saas：billing 对账 0 差异；2000 个续费订阅各恰好一次扣款；3000 个订阅每期恰好一次扣款；无到期未续订阅；所有组织都有 owner；无 dead 任务。

**观察**：
- saas_mix 的 P99 107 ms 明显高于其中单项（单项 P99 均 ≤33 ms）：sitemap（每次 1000 URL）与 FULL 写在同一个 CPU 上交错时排队。仍在候选目标内，但这是 1 核上最先吃紧的组合。
- MaaS 网关开销在 Linux 上 P50 18 ms（macOS 冒烟 4 ms）：每个付费请求 4 次 FULL 提交（预留、用量行、结算、更新行），加上假上游、客户端与服务端共用 2 个 vCPU。减少提交次数需要 billing 提供事务级 API（见 `docs/api/maas.md`）。

**局限**：与 §8 相同（cgroup 模拟、客户端同机、60 s 稳态、共享主机）；MaaS 的假上游也在同机；MaaS 未压测 embeddings、断连计费与上游故障路径；SaaS 续费只测了余额充足的情况；未做 Scale profile。

## 6. 复现

```sh
BENCH_WORK=/path/on/local/ssd benchmarks/scripts/run_local.sh        # 约 60 min；结果写入 benchmarks/results/<date>/
(cd benchmarks && go run ./cmd/gsreport results/<date>)               # 生成 §3 表格
```

单个场景：`gsload -scenario <name> [-rate N] [-sat] -pid <server pid> -state <file>`；`gsload -list` 列出场景与预算。

## 7. 局限（再次强调）

- 同机压测、非 Linux、非 1C1G、无 cgroup、page cache 不受限、同机有其他高负载进程。
- macOS `fsync` 不刷盘：FULL 写数据偏乐观。
- 时长远短于 PRD（10 min 稳态、24 h、30 min 长连接均未执行）；NORMAL/FULL、读连接数、冷缓存、磁盘压力矩阵未执行；断电级"零已确认事务丢失"未测试。
- 无 TLS/代理；客户端与服务端之间无网络 RTT。
- 逐玩家对账未完成（§4.5）。
