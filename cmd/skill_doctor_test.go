package cmd

import (
	"strings"
	"testing"
	"time"

	storage "github.com/storage-lock/go-storage"
)

// TestDoctorEmptyIsExplicit 空锁场景必须有明确输出，而不是一片空白。
func TestDoctorEmptyIsExplicit(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	rep := diagnose(doctorInput{Now: now})

	if rep.Total != 0 || rep.Held != 0 || rep.Free != 0 {
		t.Fatalf("空列表计数应为 0，实际 total=%d held=%d free=%d", rep.Total, rep.Held, rep.Free)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("空列表不应产生 finding，实际 %d 条", len(rep.Findings))
	}
	if !rep.Healthy {
		t.Error("空列表应视为 healthy")
	}
	if !strings.Contains(rep.Message, "nothing_to_check") {
		t.Errorf("空列表 message 应明说 nothing_to_check，实际 %q", rep.Message)
	}
	if !strings.Contains(rep.Message, "--prefix") {
		t.Errorf("空列表 message 应提示可能选错前缀，实际 %q", rep.Message)
	}
}

// TestDoctorHeldLockReportsRemainingLease 覆盖验收标准 #1：
// 持有中的锁要能给出 owner / fencing token / 剩余租约。
func TestDoctorHeldLockReportsRemainingLease(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "deploy",
		OwnerId:         "agent-a",
		Version:         7,
		LockCount:       1,
		LockBeginTime:   now.Add(-5 * time.Minute),
		LeaseExpireTime: now.Add(2 * time.Minute),
	}
	rep := diagnose(doctorInput{Now: now, Records: []*storage.LockInformation{info}})

	if rep.Total != 1 || rep.Held != 1 || rep.Free != 0 {
		t.Fatalf("计数错误: total=%d held=%d free=%d", rep.Total, rep.Held, rep.Free)
	}
	if len(rep.Locks) != 1 {
		t.Fatalf("应有一条持有明细，实际 %d", len(rep.Locks))
	}
	view := rep.Locks[0]
	if view.LockID != "deploy" || view.OwnerID != "agent-a" || view.Status != "held" {
		t.Fatalf("明细字段错误: %+v", view)
	}
	if view.FencingToken != 7 {
		t.Errorf("fencing_token 应为 7，实际 %d", view.FencingToken)
	}
	if view.RemainingLease != "2m0s" {
		t.Errorf("remaining_lease 应为 2m0s，实际 %q", view.RemainingLease)
	}
	if !rep.Healthy {
		t.Errorf("2 分钟余量远超续租间隔，应视为 healthy，findings=%+v", rep.Findings)
	}
}

// TestDoctorStaleHolderIsError 持有者崩溃（标记还在但租约过期）必须是 error 级。
func TestDoctorStaleHolderIsError(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "migrate",
		OwnerId:         "agent-dead",
		Version:         3,
		LockCount:       1,
		LeaseExpireTime: now.Add(-10 * time.Minute),
	}
	rep := diagnose(doctorInput{Now: now, Records: []*storage.LockInformation{info}})

	if rep.Healthy {
		t.Error("存在僵尸持有者时 healthy 必须为 false")
	}
	found := false
	for _, f := range rep.Findings {
		if f.Code == "stale_holder" && f.LockID == "migrate" && f.Severity == severityError {
			found = true
			if !strings.Contains(f.Detail, "agent-dead") {
				t.Errorf("僵尸结论应指出持有者，实际 %q", f.Detail)
			}
		}
	}
	if !found {
		t.Fatalf("缺少 stale_holder error 结论，实际 %+v", rep.Findings)
	}
	// 僵尸记录既不算 held（已过期）也不算"已释放墓碑"，计数按 free 归档。
	if rep.Free != 1 || rep.Held != 0 {
		t.Errorf("过期持有记录计数错误: held=%d free=%d", rep.Held, rep.Free)
	}
	if !strings.Contains(rep.Message, "unhealthy") {
		t.Errorf("error 级结论下 message 应带 unhealthy，实际 %q", rep.Message)
	}
}

// TestDoctorLeaseStarvedWarns 剩余租约短于一个续租间隔要提示，但不是 error。
func TestDoctorLeaseStarvedWarns(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:          "short-lease",
		OwnerId:         "agent-b",
		Version:         2,
		LockCount:       1,
		LeaseExpireTime: now.Add(10 * time.Second),
	}
	rep := diagnose(doctorInput{Now: now, Records: []*storage.LockInformation{info}})

	if !rep.Healthy {
		t.Error("仅 warn 级结论时 healthy 应为 true")
	}
	found := false
	for _, f := range rep.Findings {
		if f.Code == "lease_starved" && f.Severity == severityWarn {
			found = true
		}
	}
	if !found {
		t.Fatalf("缺少 lease_starved warn 结论，实际 %+v", rep.Findings)
	}
	if !strings.Contains(rep.Message, "degraded") {
		t.Errorf("仅有 warn 时 message 应为 degraded，实际 %q", rep.Message)
	}
}

// TestDoctorWaitersAndWriteIntent 覆盖验收标准 #2：等待队列与写意图老化时长。
func TestDoctorWaitersAndWriteIntent(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	older := now.Add(-3 * time.Minute)
	info := &storage.LockInformation{
		LockId:           "task",
		OwnerId:          "agent-holder",
		Version:          9,
		LockCount:        1,
		LeaseExpireTime:  now.Add(5 * time.Minute),
		WriteIntentOwner: "agent-writer",
		WriteIntentSince: now.Add(-2 * time.Minute),
		Waiters: []storage.LockWaiter{
			{OwnerId: "agent-early", Mode: "write", Since: older},
			{OwnerId: "agent-late", Mode: "read", Since: now.Add(-10 * time.Second)},
		},
	}
	rep := diagnose(doctorInput{
		Now:         now,
		Records:     []*storage.LockInformation{info},
		WaiterAfter: time.Minute,
		IntentAfter: 30 * time.Second,
	})

	if len(rep.Locks) != 1 {
		t.Fatalf("应有 1 条明细，实际 %d", len(rep.Locks))
	}
	view := rep.Locks[0]
	if view.WaiterCount != 2 || len(view.Waiters) != 2 {
		t.Fatalf("等待者数量错误: count=%d views=%d", view.WaiterCount, len(view.Waiters))
	}
	if view.Waiters[0].Since != older.UTC().Format(time.RFC3339Nano) {
		t.Errorf("等待登记时间应原样输出，实际 %q", view.Waiters[0].Since)
	}
	if view.WriteIntentOwner != "agent-writer" {
		t.Errorf("write_intent_owner 错误: %q", view.WriteIntentOwner)
	}
	if view.WriteIntentAge != "2m0s" {
		t.Errorf("write_intent_age 应为 2m0s，实际 %q", view.WriteIntentAge)
	}

	var longWaiter, stuckIntent bool
	for _, f := range rep.Findings {
		switch f.Code {
		case "long_waiter":
			// 只有超过阈值的那个等待者才报；10 秒的登记不该被报。
			if strings.Contains(f.Detail, "agent-late") {
				t.Errorf("未超阈值的等待者不应被报，实际 %q", f.Detail)
			}
			if strings.Contains(f.Detail, "agent-early") {
				longWaiter = true
			}
		case "stuck_write_intent":
			if f.LockID == "task" {
				stuckIntent = true
			}
		}
	}
	if !longWaiter {
		t.Fatalf("缺少 long_waiter 结论，实际 %+v", rep.Findings)
	}
	if !stuckIntent {
		t.Fatalf("缺少 stuck_write_intent 结论，实际 %+v", rep.Findings)
	}
	if !rep.Healthy {
		t.Error("这两类都是 warn，healthy 应保持 true")
	}
}

// TestDoctorThresholdsDisabled 阈值设为 0 时应关闭对应检查。
func TestDoctorThresholdsDisabled(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:           "x",
		OwnerId:          "o",
		Version:          1,
		LockCount:        1,
		LeaseExpireTime:  now.Add(time.Minute),
		WriteIntentOwner: "intruder",
		WriteIntentSince: now.Add(-time.Hour),
		Waiters:          []storage.LockWaiter{{OwnerId: "w", Mode: "write", Since: now.Add(-time.Hour)}},
	}
	rep := diagnose(doctorInput{Now: now, Records: []*storage.LockInformation{info}})
	if len(rep.Findings) != 0 {
		t.Fatalf("阈值 0 时不应产生老化结论，实际 %+v", rep.Findings)
	}
	// 关闭老化检查不影响 write_intent_age 的展示：Agent 仍需要看到它。
	if rep.Locks[0].WriteIntentAge != "1h0m0s" {
		t.Errorf("write_intent_age 应仍展示为 1h0m0s，实际 %q", rep.Locks[0].WriteIntentAge)
	}
}

// TestDoctorCapabilityGap 必备能力缺失必须是 error；补充能力缺失不算问题。
func TestDoctorCapabilityGap(t *testing.T) {
	rep := diagnose(doctorInput{
		Now:          time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC),
		Capabilities: []storage.StorageCapability{storage.CapabilityAtomicDelete},
		Missing:      []storage.StorageCapability{storage.CapabilityCAS, storage.CapabilityReliableTime},
	})
	if rep.Healthy {
		t.Error("缺少 CAS / 可靠时间必须判为不健康")
	}
	if len(rep.Findings) != 2 {
		t.Fatalf("两条缺失能力应各报一条，实际 %+v", rep.Findings)
	}
	for _, f := range rep.Findings {
		if f.Code != "storage_capability" || f.Severity != severityError {
			t.Errorf("能力缺失结论形态错误: %+v", f)
		}
	}
	if len(rep.Capabilities) != 1 || rep.Capabilities[0] != string(storage.CapabilityAtomicDelete) {
		t.Errorf("capabilities 输出错误: %+v", rep.Capabilities)
	}
	// 缺失能力是有结论的，所以 message 不能走 nothing_to_check，也不能说 healthy。
	if strings.Contains(rep.Message, "nothing_to_check") {
		t.Errorf("缺能力时不应说 nothing_to_check，实际 %q", rep.Message)
	}
	if strings.HasPrefix(rep.Message, "healthy") {
		t.Errorf("缺能力时 message 不应为 healthy，实际 %q", rep.Message)
	}
	if !strings.HasPrefix(rep.Message, "unhealthy") {
		t.Errorf("缺能力时 message 应为 unhealthy，实际 %q", rep.Message)
	}
}

// TestDoctorOrphanSweepMarker 降级后端的墓碑带清理标记时提示 info。
func TestDoctorOrphanSweepMarker(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	info := &storage.LockInformation{
		LockId:  "tomb",
		Version: 4,
		Extra: map[string]string{
			sweepMarkerKey(): "2027-01-02T11:50:00Z",
			"biz":            "keep-me",
		},
		LeaseExpireTime: now.Add(-time.Hour),
	}
	rep := diagnose(doctorInput{Now: now, Records: []*storage.LockInformation{info}})
	if !rep.Healthy {
		t.Error("清理标记只是 info，不应让整体不健康")
	}
	var orphan bool
	for _, f := range rep.Findings {
		if f.Code == "orphan_marker" && f.Severity == severityInfo {
			orphan = true
			if !strings.Contains(f.Detail, "2027-01-02T11:50:00Z") {
				t.Errorf("orphan 结论应给出标记时间，实际 %q", f.Detail)
			}
		}
	}
	if !orphan {
		t.Fatalf("缺少 orphan_marker 结论，实际 %+v", rep.Findings)
	}
	// 已释放墓碑不进持有明细，只在计数里体现。
	if len(rep.Locks) != 0 {
		t.Errorf("已释放墓碑不应进入持有明细，实际 %+v", rep.Locks)
	}
	if rep.Free != 1 {
		t.Errorf("已释放墓碑应计入 free，实际 %d", rep.Free)
	}
}

// TestDoctorLimitTruncatesHeldList 明细条数上限只截断列表，计数保持精确。
func TestDoctorLimitTruncatesHeldList(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	records := make([]*storage.LockInformation, 0, 5)
	for i := 0; i < 5; i++ {
		records = append(records, &storage.LockInformation{
			LockId:          "lock-" + itoaCount(i),
			OwnerId:         "o",
			Version:         1,
			LockCount:       1,
			LeaseExpireTime: now.Add(2 * time.Minute),
		})
	}
	rep := diagnose(doctorInput{Now: now, Records: records, Limit: 2})
	if rep.Held != 5 {
		t.Fatalf("held 计数应保持精确 5，实际 %d", rep.Held)
	}
	if len(rep.Locks) != 2 {
		t.Fatalf("明细应被截断为 2，实际 %d", len(rep.Locks))
	}
	if !rep.Truncated {
		t.Error("截断时 truncated 应为 true，否则调用方会以为只有 2 把锁")
	}
}
