# `skills --dry-run` 与 `--output=table`

> 2027-01-02 · 适用于 storage-lock-cli v0.2.x

运维和 Agent 最常问的一句话是"我先看看会发生什么"。这个文档说明两条为此而生的能力：
预演（`--dry-run`）与人类可读输出（`--output=table`）。

## 为什么不是"加个 flag 就完事"

`--dry-run` 最危险的失效方式不是报错，而是**看起来成功了、实际什么都没做**，
或者更糟：**说会成功、真跑却失败**。两种情况都会让调用方在错误的假设上继续往下走。

所以这个实现有两条硬约束：

1. 预演与真跑走**同一套业务分支**，只在最后一个写操作前停下；
2. 预演用**只读**接口（`Inspect` / `Peek` / `Counter.Get` / 令牌桶读值）读真实存储，
   并且把"真跑会不会成功"一起答出来。

第二条是重点。`real run would FAIL` 比 `planned` 有用得多 —— 前者能让 Agent 立刻改参数，
后者只能让 Agent 再赌一次。

## 唯一的 flag，挂在组上

```bash
storage-lock-cli --storage=X skills --dry-run sweep
storage-lock-cli --storage=X skills sweep --dry-run      # 同样有效
```

`--dry-run` 是 `skills` 组的 **persistent flag**，15 个子命令共用一份定义。
子命令不得再注册同名 flag —— 那会让 `sweep --dry-run` 与 `--dry-run sweep` 落到
不同的变量，正是预演最不该失效的场景（`cmd/skill_dryrun_test.go` 里有指针比对来兜这条）。

## 输出契约

预演的 JSON 与真跑同构，但带三个固定标记：

```json
{
  "success": true,
  "status": "planned",
  "lock_id": "orders",
  "owner_id": "agent-b",
  "fencing_token": 1,
  "remaining_lease": "30s",
  "dry_run": true,
  "planned": {
    "action": "acquire",
    "target": "orders",
    "owner": "agent-b",
    "note": "real run would FAIL: lock is held by agent-a until the lease ends, pass --wait to queue behind it"
  }
}
```

- **`status` 恒为 `"planned"`**，与任何真跑状态词都不重名。脚本据此判断"这一步还没发生"。
- **`success` 恒为 `true`**：预演本身成功执行了。真正的判断在 `planned.note` 里。
- **`planned.note`** 是给人读的一句话，总会说清真跑会 `succeed`、`FAIL`、还是 `no-op`。
- 预演**不输出判定类字段**（`swept`、`healthy`、`mutual_exclusion_safe` 等）。
  把 `swept=0` 当成"清理过且没有积压"是典型的误读，宁可不给。

### 覆盖范围

| 命令 | 预演依据（只读） | `planned.action` |
|---|---|---|
| `lock` | `Inspect`：同 owner 重入 / 被占 / 空闲 | `acquire` |
| `renew` | `Inspect`：当前是否由该 owner 持有 | `renew` |
| `unlock` | `Inspect`：是否 held、owner 是否匹配 | `release` |
| `with-lock` | `Inspect`：锁是否会被别人挡住 | `run` |
| `once`（claim） | `Inspect`：任务是否正被持有 | `claim` |
| `once --complete/--abort` | `Inspect`：claim 是否属于该 owner | `complete` / `abort` |
| `queue --push` | `Peek`：同 id 是否已在队列里 | `push` |
| `queue --claim` | `Peek`：队首就是真跑会拿到的那条 | `claim` |
| `queue --ack` | `Peek`：元素是否可见 | `ack` |
| `delayed-queue --push/--claim/--ack` | `Peek`：延迟是否已到 | `push` / `claim` / `ack` |
| `semaphore` | 逐 slot `Inspect`：几个空位、会落在哪个 slot、被谁占着 | `acquire` |
| `semaphore-release` | `Inspect`：slot 是否归该 owner | `release` |
| `leader-election` | `Inspect`：席位空着还是会当 follower | `acquire` |
| `rw-lock --unlock/--upgrade/--downgrade` | `Inspect`：当前模式与等待者 | `release` / `write` / `acquire` |
| `counter --add/--set/--cas/--reset` | `Counter.Get`：算出 next 值，CAS 还会预告 MISS | `write` |
| `rate-limit --take/--refill` | 令牌桶读值：ALLOWED 还是 DENIED | `acquire` / `write` |
| `sweep` | `SweepStale` 的 `DryRun` 选项（读一遍、不删） | `sweep` |

### 两条诚实的"我不知道"

预演只读一次快照，有些问题它**答不了**，这时必须在 note 里明说，而不是猜：

- `once` 的 claim：快照无法区分"这个任务早就跑完了"与"从没跑过"。
  note 会写 `a read-only snapshot cannot tell an already-done task from a fresh one`。
- `queue --claim`：快照到真跑之间可能有别的消费者插队。
  note 会说明"队首就是此刻真跑会拿到的那条"，但不承诺一定拿到。

`leader-election` 也有个坑值得知道：真跑退出时会**主动 resign**，
所以"真跑一次再预演"看到的永远是空席位。要构造占位场景得用 `lock` 把它钉住。

## `--output=table`

`--output=table` 是全局 flag，非 skills 命令由 `cmd/root.go` 的 `printTable` 渲染；
skills 命令因为统一走 `emit` / `printPlan`，表格分支在那里单独接出（`cmd/table.go`）。

```bash
storage-lock-cli --storage=X --output=table skills doctor
storage-lock-cli --storage=X --output=table skills observe
storage-lock-cli --storage=X --output=table skills --dry-run queue --id=jobs --push --item=a
```

首行永远是结论，失败时第一行就是 `ERROR <原因>` —— 排障是从上往下读的，
把错误埋在表格末尾等于没报。

```
DRY-RUN  status=planned
lock=jobs owner=- token=0

ACTION  TARGET  OWNER  ITEM  NOTE
push    jobs    -      a     would enqueue this item
```

渲染的明细块：doctor 的 `SEVERITY/CODE/LOCK_ID/DETAIL`、observe 的
`LOCK_ID/STATUS/MODE/OWNER/COUNT/VERSION/LEASE/WAITERS`、proto 的
`STATE/LOCK_ID/OWNER/TOKEN/EXPIRED/WAITERS`、队列的 `ITEM_ID/HELD/READY_AT/PAYLOAD`、
等待者的 `WAITER/MODE/SINCE`，以及预演的 `ACTION/TARGET/OWNER/ITEM/NOTE`。

没有任何明细可渲染时，表格会显式写 `no detail fields` ——
只印一行 `OK` 会让人分不清"跑过且干净"和"根本没跑"。

## 验证

```bash
cd storage-lock-cli && GOWORK=off go test -count=1 ./...
```

端到端用例用 sqlite3 + 临时库真跑（内存存储在每次 `Execute` 之间会丢失状态，
"先真跑再预演"根本复现不了）：

- `TestE2ELockThenDryRunReenter`：真持锁 → 预演同 owner 重入 → `status` 复核令牌仍是 1
- `TestE2EDryRunReportsContention`：预演说 FAIL 且点名持有者，真跑确实 BUSY
- `TestE2EUnlockDryRunThenReal`：预演结论与真跑一致（含 owner 不符的失败路径）
- `TestE2EQueueDryRunPushIsNoop`：预演 push 后 `peek` 仍是 0 条
- `TestE2ESweepDryRunDoesNotSweep`：预演清理后记录还在
- `TestE2ESemaphoreDryRunCountsRealSlots`：占掉 slot 0 后预演指向 slot 1，满池预告 `no_permit`
- `TestE2ELeaderElectionDryRunWritesNothing`：预演后 `status` 仍是 `free`
- `TestE2EDryRunTableOutput`：预演与 doctor 两条路都能出表格

单测在 `cmd/skill_dryrun_test.go`（预演契约、flag 遮蔽检测、表格各明细块的渲染）
与 `cmd/skill_dryrun_e2e_test.go`（上面这些端到端用例）里。
