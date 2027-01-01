# skills doctor：锁体检

日期：2027-01-02
状态：已实现（`storage-lock-cli` 的 `skills doctor` 子命令）

## 为什么要有它

`observe` 回答"现在有什么锁"，`sweep` 负责清理。两者之间缺一个环节：**判断现在是不是有问题**。
真实运维里最常见的四个问题是——持有者进程崩了但记录还挂着、租约只剩几秒还没续、
等待者排了很久没人释放、写意图登记者已经死了把新写者一直挡着。
过去要回答这些问题得手工跑 `observe` 再逐条比对时间，Agent 更没法判断"该不该动手"。

`doctor` 把这四类判断固化成机器可读的结论，只做一次 `ListLocks` + 一次 `GetTime`，**零写入**。

## 输出契约

一行 JSON，字段延续 `skillResult`：

| 字段 | 含义 |
|---|---|
| `status` | `healthy` / `unhealthy`（后者表示存在 error 级结论） |
| `healthy` | 布尔，与 `status` 同义，便于直接 `if` |
| `message` | 一句话结论，前缀是 `nothing_to_check` / `healthy` / `degraded` / `unhealthy` |
| `storage_name` / `capabilities` / `missing_capabilities` | 存储身份与能力位，`missing` 来自 `storage.CheckCapabilities` |
| `total` / `held_count` / `free_count` | 精确计数，不受 `--limit` 影响 |
| `locks` | 仍被持有的锁明细（`remaining_lease` / `waiters` / `write_intent_age` 等） |
| `findings` | 诊断结论数组，见下表 |
| `truncated` | 明细被 `--limit` 截断时为 true |

`findings` 每条是 `{code, severity, lock_id?, detail}`。**调用方按 `code` 分支，不要解析 `detail` 文本**——
这是与 `emit` 契约配套的稳定标识。

## 结论码与严重度

| code | severity | 触发条件 | 意味着什么 |
|---|---|---|---|
| `storage_capability` | error | `CheckCapabilities` 返回非空 | 缺 CAS 则互斥性根本不成立；缺可靠时间则租约判断不可信 |
| `stale_holder` | error | `LockCount>0` 且租约已过期 | 持有者崩溃未释放，等待者被卡住，需要 `sweep --stale` 或人工介入 |
| `lease_starved` | warn | 剩余租约 < 一个续租间隔（`DefaultLeaseRefreshInterval` 30s） | 看门狗下一拍跟不上就会被抢占 |
| `long_waiter` | warn | 某个等待者已排队超过 `--waiter-stale` | 前面的人没在推进，或队列登记没被清理 |
| `stuck_write_intent` | warn | 写意图登记超过 `--intent-stale` | 登记者若已退出，新写者一直被挡 |
| `orphan_marker` | info | 墓碑 `Extra` 带 `storage-lock-sweep-cleaned` 标记但记录还在 | 降级后端的清理路径走过的痕迹，等下一轮或确认保留期 |

只有 `error` 会把 `healthy` 置为 false；`warn` 是活性/卫生提示，不影响"当前仍互斥"这一事实。

## 边界与取舍

- **零写入**：`doctor` 不做任何 `Update`/`Delete`。它建议的修复动作只写在 `detail` 里，由人或 `sweep` 决定。
- **只列持有中的明细**：成百上千的已释放墓碑没有诊断价值，只进 `free_count`；需要全量看用 `observe`。
- **空库必须明确**：一条记录都没有且没有任何结论时，`message` 输出 `nothing_to_check` 并提示可能选错 `--prefix`，
  避免调用方把"没输出"误解为"一切正常"。
- **能力缺失不被空库掩盖**：即使 `total=0`，缺必备能力仍会产出 error 结论，`message` 不会走 `nothing_to_check`。
- **阈值可关**：`--waiter-stale 0s`、`--intent-stale 0s` 关闭对应老化检查；关闭后 `write_intent_age` 仍照常展示。
- **时钟基准**：所有时长相对 `rootStorage.GetTime` 计算，不用本机时钟——多机部署时本机时钟偏移会让结论互相矛盾。
- **清理标记键是硬编码**：核心库的 `sweepCleanedMarkerKey` 是私有常量，`doctor` 按契约复制了一份（`sweepMarkerKey()`）。
  一旦核心库改 key，`doctor` 会漏报 `orphan_marker`（少报，不会误报），已在代码注释里写明。

## 验证

单元测试在 `cmd/skill_doctor_test.go`，覆盖空库、持有明细、僵尸、租约饥饿、等待者与写意图老化、
阈值关闭、能力缺失、清理标记、截断共 9 个用例，均为对纯函数 `diagnose(doctorInput)` 的断言。

真实后端端到端（sqlite3，`/tmp` 临时库）：

- 空库 → `nothing_to_check`
- `skills lock --id=deploy --ttl=5m` → `healthy: 1 record(s), 1 held`，明细含 `fencing_token:1`、`remaining_lease:"5m0s"`
- `skills lock --id=short --ttl=3s` → `degraded`，`lease_starved` warn
- 读者持锁 + 写者 `rw-lock --wait` → 明细出现 `waiter_count:1` / `write_intent_owner` / `write_intent_age`；
  以 `--waiter-stale=2s --intent-stale=1s` 复查 → 同时产出 `stuck_write_intent` 与 `long_waiter`
- 3 秒租约的锁放 5 分钟后 → `unhealthy`，`stale_holder` error
- 锁住后 `sweep --retention=0s` 真删 → 记录消失，`doctor` 回到 `nothing_to_check`
