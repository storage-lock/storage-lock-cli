package cmd

import (
	"testing"
	"time"

	storage "github.com/storage-lock/go-storage"
)

// TestProtoEmptyIsSafe 空命名空间必须报"安全"而不是什么都不说。
//
// 语义上，没有任何记录时不可能有僵尸——互斥性在真空里是成立的。
// 但如果消息里不提示 --prefix 可能选错，运维会误以为集群真的空闲。
func TestProtoEmptyIsSafe(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	snap := classifyProtoRecords(nil, now, 10*time.Minute, 50)

	if snap.Counts.Total != 0 {
		t.Fatalf("空列表 total 应为 0，实际 %d", snap.Counts.Total)
	}
	if !snap.MutualExclusionSafe {
		t.Error("空列表必须判定为安全")
	}
	if snap.Records == nil {
		t.Error("records 应为非 nil 空切片，避免 JSON 输出 null")
	}
	if snap.Message == "" || !contains(snap.Message, "idle") {
		t.Errorf("空列表 message 应明说集群空闲，实际 %q", snap.Message)
	}
	if !contains(snap.Message, "--prefix") {
		t.Errorf("空列表 message 应提示可能选错前缀，实际 %q", snap.Message)
	}
}

// TestProtoLiveLeaseIsHeld 有效租约必须归为 held，并给出剩余租约。
func TestProtoLiveLeaseIsHeld(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "deploy",
		OwnerId:         "agent-a",
		Version:         7,
		LockCount:       1,
		LeaseExpireTime: now.Add(90 * time.Second),
	}
	snap := classifyProtoRecords([]*storage.LockInformation{info}, now, 10*time.Minute, 50)

	if snap.Counts.Held != 1 || snap.Counts.Zombie != 0 || snap.Counts.Tombstone != 0 {
		t.Fatalf("计数错误: %+v", snap.Counts)
	}
	if !snap.MutualExclusionSafe {
		t.Error("有效租约必须判定为安全")
	}
	rec := snap.Records[0]
	if rec.State != protoStateHeld {
		t.Errorf("state 应为 held，实际 %q", rec.State)
	}
	if rec.OwnerID != "agent-a" || rec.FencingToken != 7 {
		t.Errorf("明细错误: owner=%q token=%d", rec.OwnerID, rec.FencingToken)
	}
	if rec.RemainingLease != "1m30s" {
		t.Errorf("剩余租约应为 1m30s，实际 %q", rec.RemainingLease)
	}
}

// TestProtoZombieBreaksSafety 这是本命令存在的理由：
// 记录仍写"持有"但租约早已过期 → 互斥性可能已被破坏，必须报 unsafe。
//
// 关键断言：剩余租约是负数，被格式化成 expired_for 而不是 remaining_lease。
func TestProtoZombieBreaksSafety(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "deploy",
		OwnerId:         "agent-crashed",
		Version:         9,
		LockCount:       1,
		LeaseExpireTime: now.Add(-30 * time.Minute),
	}
	snap := classifyProtoRecords([]*storage.LockInformation{info}, now, 10*time.Minute, 50)

	if snap.Counts.Zombie != 1 {
		t.Fatalf("僵尸计数应为 1，实际 %+v", snap.Counts)
	}
	if snap.MutualExclusionSafe {
		t.Error("存在僵尸记录时必须判定为不安全")
	}
	rec := snap.Records[0]
	if rec.State != protoStateZombie {
		t.Errorf("state 应为 zombie，实际 %q", rec.State)
	}
	if rec.ExpiredFor != "30m0s" {
		t.Errorf("expired_for 应为 30m0s，实际 %q", rec.ExpiredFor)
	}
	if rec.RemainingLease != "" {
		t.Errorf("僵尸不应带 remaining_lease，实际 %q", rec.RemainingLease)
	}
	if !contains(snap.Message, "sweep") {
		t.Errorf("僵尸场景 message 应给出清理指引，实际 %q", snap.Message)
	}
}

// TestProtoGracePeriodIsNotZombie 刚过期几秒的记录不能报僵尸。
//
// 看门狗一轮续租失败、网络抖动都会造成短时间"看似过期"，
// 若立刻报 unsafe，Agent 会频繁误判并去抢锁，反而制造冲突。
func TestProtoGracePeriodIsNotZombie(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "deploy",
		OwnerId:         "agent-slow",
		LockCount:       1,
		LeaseExpireTime: now.Add(-2 * time.Second),
	}
	snap := classifyProtoRecords([]*storage.LockInformation{info}, now, 10*time.Minute, 50)

	if snap.Counts.Zombie != 0 {
		t.Fatalf("宽限期内的记录不应算僵尸，实际 %+v", snap.Counts)
	}
	if snap.Counts.Held != 1 {
		t.Fatalf("宽限期内应按 held 处理，实际 %+v", snap.Counts)
	}
	if !snap.MutualExclusionSafe {
		t.Error("宽限期不应影响安全判定")
	}
}

// TestProtoZeroZombieAfterReportsAnyExpiry --zombie-after=0 表示任何过期都算僵尸。
// 这是给"宁可误报也不要放过"的严格运维模式留的开关。
func TestProtoZeroZombieAfterReportsAnyExpiry(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "deploy",
		LockCount:       1,
		LeaseExpireTime: now.Add(-time.Nanosecond),
	}
	snap := classifyProtoRecords([]*storage.LockInformation{info}, now, 0, 50)

	if snap.Counts.Zombie != 1 || snap.MutualExclusionSafe {
		t.Fatalf("阈值为 0 时任何过期都算僵尸，实际 counts=%+v safe=%v", snap.Counts, snap.MutualExclusionSafe)
	}
}

// TestProtoTombstoneIsNotUnsafe 已释放的记录只是待清理，不影响互斥性。
//
// 把墓碑误报成不安全，会让 Agent 对着空集群也不敢动手——这比漏报更糟。
func TestProtoTombstoneIsNotUnsafe(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	infos := []*storage.LockInformation{
		{LockId: "a", LockCount: 0, Version: 12},
		{LockId: "b", LockCount: 0, Version: 30, LeaseExpireTime: now.Add(-time.Hour)},
	}
	snap := classifyProtoRecords(infos, now, 10*time.Minute, 50)

	if snap.Counts.Tombstone != 2 || snap.Counts.Zombie != 0 {
		t.Fatalf("两条都应为墓碑，实际 %+v", snap.Counts)
	}
	if !snap.MutualExclusionSafe {
		t.Error("墓碑不影响互斥性")
	}
}

// TestProtoMixedSetCountsAreExact 混合场景：三种状态同时存在，计数与安全判定都要正确。
func TestProtoMixedSetCountsAreExact(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	infos := []*storage.LockInformation{
		{LockId: "live", LockCount: 1, OwnerId: "a", LeaseExpireTime: now.Add(time.Minute)},
		{LockId: "dead", LockCount: 1, OwnerId: "b", LeaseExpireTime: now.Add(-time.Hour)},
		{LockId: "gone", LockCount: 0, Version: 3},
		{LockId: "shared", LockCount: 3, OwnerId: "c", LeaseExpireTime: now.Add(30 * time.Second)},
	}
	snap := classifyProtoRecords(infos, now, 10*time.Minute, 50)

	if snap.Counts.Total != 4 || snap.Counts.Held != 2 || snap.Counts.Zombie != 1 || snap.Counts.Tombstone != 1 {
		t.Fatalf("计数错误: %+v", snap.Counts)
	}
	if snap.MutualExclusionSafe {
		t.Error("有一条僵尸时必须 unsafe")
	}
	// 明细按 lock_id 排序，调用方能稳定 diff。
	want := []string{"dead", "gone", "live", "shared"}
	for i, w := range want {
		if snap.Records[i].LockID != w {
			t.Fatalf("第 %d 条应为 %s，实际 %s", i, w, snap.Records[i].LockID)
		}
	}
}

// TestProtoLimitCapsRecordsButNotCounts --limit 只截明细，不改计数。
// 这是"counts 永远精确"的契约，破坏它会让 Agent 以为集群只有 2 把锁。
func TestProtoLimitCapsRecordsButNotCounts(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	infos := make([]*storage.LockInformation, 0, 5)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		infos = append(infos, &storage.LockInformation{
			LockId: id, LockCount: 1, LeaseExpireTime: now.Add(time.Minute),
		})
	}
	snap := classifyProtoRecords(infos, now, 10*time.Minute, 2)

	if snap.Counts.Total != 5 || snap.Counts.Held != 5 {
		t.Fatalf("limit 不应影响计数，实际 %+v", snap.Counts)
	}
	if len(snap.Records) != 2 {
		t.Fatalf("明细应被截断为 2 条，实际 %d", len(snap.Records))
	}
}

// TestProtoOrdersWaiterAndWriteIntent 等待者与写意向要透传，
// 让 Agent 知道"就算我安全地拿到锁，也会堵住别人"。
func TestProtoOrdersWaiterAndWriteIntent(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:           "jobs",
		LockCount:        1,
		LeaseExpireTime:  now.Add(time.Minute),
		Waiters:          []storage.LockWaiter{{OwnerId: "w1"}, {OwnerId: "w2"}, {OwnerId: "w3"}},
		WriteIntentOwner: "writer-x",
	}
	snap := classifyProtoRecords([]*storage.LockInformation{info}, now, 10*time.Minute, 50)

	rec := snap.Records[0]
	if rec.Waiters != 3 {
		t.Errorf("等待者数应为 3，实际 %d", rec.Waiters)
	}
	if rec.WriteIntentOwner != "writer-x" {
		t.Errorf("写意向持有者应为 writer-x，实际 %q", rec.WriteIntentOwner)
	}
}

// TestProtoNilRowsAreIgnored List 迭代器可能返回 nil 行（存储实现差异），不能因此 panic。
func TestProtoNilRowsAreIgnored(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	snap := classifyProtoRecords([]*storage.LockInformation{nil, nil}, now, 10*time.Minute, 50)

	if snap.Counts.Total != 0 || len(snap.Records) != 0 {
		t.Fatalf("nil 行必须被忽略，实际 counts=%+v records=%d", snap.Counts, len(snap.Records))
	}
}

// TestProtoZeroLeaseTimeIsZombie 时间戳缺失的记录无法证明"仍被占用"，
// 按僵尸处理是保守选择：宁可让 Agent 先清理，也不要相信一个没有有效期的主张。
func TestProtoZeroLeaseTimeIsZombie(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{LockId: "legacy", LockCount: 1}
	snap := classifyProtoRecords([]*storage.LockInformation{info}, now, 10*time.Minute, 50)

	if snap.Counts.Zombie != 1 {
		t.Fatalf("缺租约时间戳的占位记录应算僵尸，实际 %+v", snap.Counts)
	}
	if rec := snap.Records[0]; rec.ExpiredFor != "" || rec.RemainingLease != "" {
		t.Errorf("无可比时间戳时不应编造时长: %+v", rec)
	}
}

// contains 是小写的 strings.Contains 别名，测试里避免再导入 strings。
func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
