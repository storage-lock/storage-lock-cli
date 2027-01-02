# Changelog

## v0.3.3
_发布日期：2027-01-02_

### 新增

- **`skills` 组统一 `--dry-run`**：15 组、20 个破坏性子命令都能"先看后果再动手"。
  预演与真跑走同一套分支，只在最后写操作前停；只读接口（`Inspect`/`Peek`/
  `Counter.Get`/令牌桶读值）直接回答"真跑会不会成功 / 失败（点名持有者）/ 幂等空操作"。
  `status` 固定 `planned`，与所有真跑状态词不重名；刻意不输出 `swept`/`healthy`/
  `mutual_exclusion_safe` 等判定字段。两处只读快照答不了的（`once` 的"已完成 vs 从未执行"、
  `queue --claim` 的插队）在 note 里明说。详见 `docs/guides/2027-01-02-skills-dry-run-and-table.md`。
- **`--output=table`**：`skills` 全部子命令加表格渲染，首行恒为结论
  （`DRY-RUN status=…` / `OK` / `ERROR <原因>`），明细块按结果类型分行。
- **`skills proto`**：一条字段回答"此刻动手安不安全"（`mutual_exclusion_safe`），
  详见 `docs/guides/2027-01-02-skills-proto.md`。

- **`skills doctor`**：只读锁体检。把"哪里不对"固化成机器可读结论：僵尸持有者
  （`stale_holder`，error）、最后时刻租约（`lease_starved`）、排队过久的等待者
  （`long_waiter`）、卡住的写意图（`stuck_write_intent`）、墓碑清理标记残留
  （`orphan_marker`）、存储必备能力缺失（`storage_capability`）。只做一次
  `ListLocks` + 一次 `GetTime`，**零写入**；每条结论带稳定 `code` 与
  `error/warn/info` 严重度，顶层 `healthy` 仅在出现 error 时为 false；空库输出
  `nothing_to_check` 而不是一片空白。详见 `docs/guides/2027-01-02-skills-doctor.md`。

### 依赖

- **`go-remote-storage` v0.2.2 → v0.2.7**、**`go-storage-lock-coordination` v0.3.0 → v0.3.3**：
  带上对象存储族条件删除 TOCTOU、入站限流、可过期许可续租、CAS 重试尊重 ctx、版本耗尽不回绕。
- 升级到 `go-storage` v0.2.3 / `go-storage-lock` v0.4.5：拿到墓碑保留排队登记与 `Extra`、
  `Renew` 版本冲突重试上限、`Inspect` 深拷贝、清理路径按 `CapabilityAtomicDelete` 分流
  四个修复。**升级前 `skills sweep` 在不支持条件删除的后端（如 sqlite3、S3 族）会直接
  物理删除僵尸记录**，升级后改为 CAS 改写墓碑并在 `meta` 打 `storage-lock-sweep-cleaned`
  水位标记，`skills doctor` 会以 `orphan_marker` 报出来。

## v0.3.1
_发布日期：2026-12-30_

- build: 依赖对齐到 go-storage v0.2.0 / go-storage-lock v0.3.8

## v0.3.0
_发布日期：2026-12-30_

### 新增

- **`skills sweep`**：清理陈旧锁记录。默认只删已释放且超过保留期的墓碑
  （`--retention`，默认 30 天），**绝不碰仍在持有中的记录**，哪怕租约早已过期。
  `--stale 1h` 是运维手动动作，额外清理"持有者崩溃后再没释放"的僵尸记录；
  `--dry-run` 只预览不删除。输出 `swept/eligible/skipped_held/failed/truncated/stale/ids`。
  清理依赖 `go-storage-lock` 的 `Sweep` / `SweepStale`，各服务端共用同一口径。
- **`skills status` / `skills observe` 的 `waiters` 改为数组**：每条等待登记输出
  `owner_id` / `mode`（read|write）/ `since` / `until`（服务端时钟，RFC3339），
  另加 `waiter_count` 保留原来的个数口径。此前只有个数，Agent 判断"还轮不轮得到我、
  前面的队要等多久"时只能猜。旧记录没有 `until` 时该字段留空，不伪造成"现在"。

### 变更

- **依赖 `go-storage-lock-coordination` v0.2.0 → v0.3.0**：带上队列按入队顺序交付、
  payload 跨租约存活、`Ack` 后永久不可见、`RateLimiter` 令牌饿死四个上游修复；
  `skills queue/ratelimit` 的语义因此与上游一致。
- **`--storage=cloud` 不再内置默认地址**：本项目不自带公共托管服务。服务端地址
  只会来自 `--dsn`、`STORAGE_LOCK_CLOUD_URL`、本地 `endpoints.json` 或验签通过的
  发现文档；都没有时直接报 `cloud storage needs a server URL`，不会把请求发往
  任何第三方域名。地址可迁移机制（身份绑凭据 + 签名发现文档 + 308 跟随）不变。
- **`--storage=firebase` 同样去掉内置默认公开项目**：未给 `--dsn` 时报错。
  该后端本身不声明 CAS，只能用于演示与读写记录，不能当锁后端。

### 修复

- **`skills observe --stale` 把已释放墓碑误计成僵尸**：此前 `stale` 统计的是
  "未持有且租约过期很久"，把 `lock_count=0` 的正常墓碑也算进去了，运维会
  以为有大量僵尸记录。现在只统计 `lock_count>0`（仍标记为持有）且租约过期
  超过窗口的记录。


## v0.2.5

### 修复

- **`go install` 得到的二进制版本显示为 `dev`**：版本只靠 goreleaser 的
  `-ldflags` 注入，源码安装路径完全没有版本信息，用户无法自查装的是哪个版本。
  现在回退读 Go 构建信息（`debug.ReadBuildInfo` 的模块版本与 `vcs.revision`），
  优先级：注入值 > buildinfo > "dev"。

## v0.0.3
_发布日期：2026-10-24_

- build: require published go-events v0.0.5

## v0.0.2
_发布日期：2026-10-12_

- build: 去掉最后一批本地 replace，改为已发布版本

## v0.0.1
_发布日期：2026-10-12_

- build: 依赖改为已发布版本，移除本地 replace

## v0.2.0（首个带二进制发布的版本）

### 发布

- 新增 `.goreleaser.yaml` 与 `.github/workflows/release.yaml`：打 `v*` tag 自动
  构建 Linux/macOS/Windows × amd64/arm64(+linux armv7)、生成 sha256 校验和、
  创建 GitHub Release。
- 版本号由 `-ldflags` 注入；`--version` 与 `version` 子命令输出结构化信息，
  且不再要求 `--storage`（新机器上第一步就能查到版本）。

### 修复

- **发行二进制里 sqlite3 后端不可用**：goreleaser 用 `CGO_ENABLED=0` 交叉编译，
  而 mattn/go-sqlite3 需要 CGO。现在内置纯 Go 驱动 `modernc.org/sqlite`，
  并在运行时把它注册成 `sqlite3`，DSN 写法与行为对用户完全不变。
- **sqlite3 连续命令报 `SQLITE_BUSY`**：SQLite 默认 `busy_timeout=0` +
  `journal_mode=delete`，第二个进程一写就立刻失败。现在给未显式指定参数的
  DSN 自动补 `busy_timeout=5000`、`journal_mode=WAL`、`synchronous=NORMAL`、
  `txlock=immediate`；用户写明的参数一律优先。
- 依赖升级到 go-storage-lock / coordination / remote-storage / sqlite3-storage
  的 v0.2.0，解锁 7 个新协作原语与云端地址迁移能力。


### 新增：Agent 协作原语（`skills` 子命令组扩容）

从 8 个命令扩到 15 个，覆盖底层库已有但此前没暴露给 Agent 的能力：

- `skills once`：全集群只允许成功执行一次的任务（`claimed` / `busy` / `already_ran`），
  支持 `--complete` / `--abort` / `--hold`；
- `skills queue`：可见性超时工作队列，消费者崩溃后元素自动重新可见（`--push/--claim/--ack/--peek/--wait`）；
- `skills delayed-queue`：每个元素带延迟的队列，用于退避重试而不是 `sleep`；
- `skills counter`：分布式原子计数器（读/加/设/CAS/重置）；
- `skills rate-limit`：分布式令牌桶限流（`allowed`/`denied`，`--wait` 轮询）；
- `skills rw-lock`：读写锁（`--mode=read|write`、`--upgrade`/`--downgrade`/`--unlock`）；
- `skills observe`：一次 `List` 拿到全局快照（总数/持有数/僵尸数）并按 id 排序，便于 diff；
- `skills status` 现在返回完整视图：owner、fencing token、剩余租期、等待者、写意图、`--meta` 元数据；
- `skills lock` 新增 `--meta key=value`（随锁记录原子保存）与 `--fair`（跨进程 FIFO 排队）。

### 修复

- **冷启动并发首次使用会分裂成多个租户**（最严重）：同一台机器上 N 个 Agent 进程
  同时首次使用云端后端时，每个进程各自领取一份 secret，落进互不相干的命名空间，
  表现为"分布式锁偶尔完全失效且不报错"。实测 12 进程出现 2~7 个持锁者。
  现在领取凭据是临界区，用跨进程文件锁（flock / LockFileEx）排队并二次读文件；
  修复后 5 轮 × 12 进程冷启动均为精确 1 个持锁者。已加子进程级回归测试。
- `skills lock --meta` 会把调用方申请的 `--ttl` 悄悄改回默认 5 分钟：
  元数据写入会刷新租约，而当时用默认选项构造锁。现改用同一份选项。
- `skills rw-lock` 的 `--upgrade`/`--downgrade` 不再强制要求 `--mode`。
- `skills queue`/`delayed-queue` 的 `--claim` 之前未注册成 flag（只能走默认分支）。
- 队列 `Peek` 结果缺少 JSON tag，输出成 Go 字段名，Agent 无法按字段解析。
- docs: 添加公开 Firebase 项目创建指南
- feat: 内置默认公开 Firebase 项目实现零配置
- feat: 新增 Firebase Realtime Database 存储支持
- docs: 补充云端存储后端指南用于多 Agent 分布式协作
- chore: 更新 skills 子模块到最新提交
- feat: 新增 memory 和 sqlite3 免费存储后端支持
- docs: README 新增 Agent 协作 SKILL 章节并链接独立仓库
- chore: skills 改为 git submodule，指向 go-storage-lock-skills 仓库
- chore: 删除本地 skills 目录，准备改为 submodule
- feat: 接入 sqlserver 别名并标注暂不可用，TiDB 验证通过
- test: 修正选主断言，改为直接验证互斥窗口与令牌递增
- test: 冒烟脚本补充租约到期接管与看门狗长跑场景
- feat: 接入 redis 后端，Agent 协作可用最低延迟的存储
- fix: with-lock 获取失败时先读 ctx.Err 再取消，避免掩盖真实原因
- test: 补齐 skills 命令的单元测试与端到端冒烟脚本
- feat: 增加供 Agent 协作的 skills 命令组与 SKILL 定义
