# skills proto：一条字段回答"现在动手安不安全"

日期：2027-01-02
状态：已实现（`storage-lock-cli` 的 `skills proto` 子命令）

## 为什么还要再造一个命令

`observe` 告诉你"现在有什么"，`doctor` 告诉你"哪里不健康、该修什么"。
但 Agent 动手前的最后一个问题不是这两个，而是：**此刻拿到锁，会不会和别人撞上？**

这个问题过去要靠人把 `observe` 的输出按租约时间再筛一遍。更糟的是 `doctor` 的
`stale_holder` 用的是"过期 1 分钟以上"这条阈值——它回答的是"该不该清理"，
不是"现在安不安全"。两个问题差一个量级：租约过期 3 秒的持有者照样可能正在写。

`proto` 把每条记录归到三种语义状态之一，再用**一个布尔字段**给出结论。

## 三种状态

| 状态 | 判据 | 对调用方的意义 |
|---|---|---|
| `held` | `lock_count>0` 且租约未过期 | 现在动它会互相阻塞 |
| `zombie` | `lock_count>0` 但租约过期超过 `--zombie-after` | **唯一会破坏互斥性的状态**：别人已可合法抢到，旧持有者却还以为什么都没发生 |
| `tombstone` | `lock_count==0` | 只是还没被保留期清掉的已释放记录，不影响互斥 |

`mutual_exclusion_safe` 在**没有任何 zombie** 时为 `true`。这是本命令的核心产出，
脚本直接 `if not safe: 先清理再动手`。

## 输出契约

一行 JSON，延续 `skillResult`：

| 字段 | 含义 |
|---|---|
| `status` | `safe` / `unsafe`（与 `mutual_exclusion_safe` 同义，便于直接分支） |
| `mutual_exclusion_safe` | 布尔，**刻意用指针**：`false` 必须能被读到（若带 `omitempty`，`false` 时字段消失，脚本读不到就误判为安全） |
| `total` / `held_count` / `free_count` / `zombie` | 精确计数，**不受 `--limit` 影响** |
| `proto_counts` | 同上的结构化版本（`total` / `held` / `zombie` / `tombstone`） |
| `proto_records` | 逐条归类；`held` 带 `remaining_lease`，`zombie` 带 `expired_for`（绝不用负数伪装成"剩余"） |
| `message` | 一句话结论 + 下一步建议（有 zombie 时直接告诉你跑 `skills sweep --stale`） |

## 参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `--prefix` | 空 | 只看某个命名空间 |
| `--zombie-after` | `10m` | 过期多久才算僵尸；`0s` = 任何过期都算（严格运维模式） |
| `--limit` | `50` | 只截逐条明细；`0` = 不限。计数永远精确 |

## 为什么 `--zombie-after` 默认 10 分钟

看门狗一轮续租失败、网络抖动、GC 停顿都会造成"短暂看着像过期"。
若刚过期 2 秒就报 `unsafe`，Agent 会频繁误判并去抢锁，**反而制造冲突**。
10 分钟的默认值意味着"这确实是崩溃而不是抖动"。要更严格就用 `0s`。

## 三个边界（都有单测）

1. **租约时间戳为零**的记录无法证明"仍被占用"→ 按 `zombie` 处理。宁可让 Agent
   先清理，也不要相信一个没有有效期的主张。
2. **墓碑永远不影响安全判定**。把墓碑报成不安全，会让 Agent 对着空集群也不敢动手——
   这比漏报更糟。
3. **nil 行被忽略**，不 panic。不同存储实现的迭代器行为不一致。

## 实测

```bash
# 安全：一把有效租约的锁
storage-lock-cli --storage=sqlite3 --dsn=/tmp/demo.db skills proto
# {"success":true,"status":"safe","mutual_exclusion_safe":true,
#  "proto_counts":{"total":1,"held":1,"zombie":0,"tombstone":0,d...}}

# 不安全：持有者崩了，租约过期 9 秒
storage-lock-cli --storage=sqlite3 --dsn=/tmp/zomb.db skills proto --zombie-after=5s
# {"success":true,"status":"unsafe","zombie":1,"mutual_exclusion_safe":false,
#  "proto_records":[{"state":"zombie","lock_id":"deploy","owner_id":"agent-crashed",
#                    "fencing_token":1,"expired_for":"9s"}]}
```

## 与 `doctor` / `observe` 的关系

三者都是只读、都是一次 `GetTime` + 一次 `ListLocks`：

- `observe` → 快照（有什么）
- `doctor` → 诊断（哪里坏了、怎么修，6 类 finding code）
- `proto` → 授权（现在能不能动手，一个布尔）

不合并成一个命令，是因为它们的**输出契约不同**：`observe` 要明细，`doctor` 要可执行结论，
`proto` 要一个能直接 `if` 的判断。合并会让所有调用方都多付不需要的字段。
