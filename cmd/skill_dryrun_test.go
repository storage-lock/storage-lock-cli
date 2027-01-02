package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	coordination "github.com/storage-lock/go-storage-lock-coordination"
)

// TestPlanStatusIsItsOwnWord 预演与真跑必须用不同的 status 词。
//
// 这不是风格问题：脚本一旦把 planned 当成 released，就会在"什么都没做"之后
// 认为资源已经释放，从而跳过真正的清理 —— 这是 --dry-run 最危险的失效方式。
func TestPlanStatusIsItsOwnWord(t *testing.T) {
	realStatuses := []string{"released", "completed", "aborted", "acked", "pushed",
		"claimed", "held", "swept", "dry_run"}
	for _, s := range realStatuses {
		if s == planStatus {
			t.Fatalf("planStatus %q 与真跑状态词重名，脚本将无法区分预演与结果", planStatus)
		}
	}
	if planStatus != "planned" {
		t.Fatalf("planStatus = %q，契约是 planned", planStatus)
	}
}

// TestPrintPlanAlwaysMarksDryRun 预演输出必须自带 dry_run 与 planned。
func TestPrintPlanAlwaysMarksDryRun(t *testing.T) {
	var buf bytes.Buffer
	f := skillResult{LockID: "orders"}
	plan := plannedAction{Action: actionRelease, Target: "orders", Owner: "agent-a", Note: "would release"}
	if err := writeTable(&buf, planResult(f, plan)); err != nil {
		t.Fatalf("writeTable 出错: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"DRY-RUN", "status=planned", "release", "orders", "agent-a"} {
		if !strings.Contains(out, want) {
			t.Errorf("表格输出缺少 %q：\n%s", want, out)
		}
	}
}

// planResult 复刻 printPlan 的字段组装（不写 stdout），让表格渲染可单测。
func planResult(f skillResult, plan plannedAction) skillResult {
	f.Success = true
	f.Status = planStatus
	f.DryRun = true
	f.Planned = &plan
	f.Error = ""
	return f
}

// TestPrintPlanJSONHasDryRunMarker 核对 JSON 契约：dry_run=true 且 planned 非空。
func TestPrintPlanJSONHasDryRunMarker(t *testing.T) {
	res := planResult(skillResult{LockID: "jobs", ItemID: "a"}, plannedAction{
		Action: actionPush, Target: "jobs", ItemID: "a", Note: "would enqueue",
	})
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["dry_run"] != true {
		t.Fatalf("dry_run 应为 true，实际 %#v", got["dry_run"])
	}
	if got["status"] != planStatus {
		t.Fatalf("status 应为 planned，实际 %#v", got["status"])
	}
	planned, ok := got["planned"].(map[string]any)
	if !ok {
		t.Fatalf("planned 字段缺失或类型不对: %#v", got["planned"])
	}
	if planned["action"] != actionPush || planned["target"] != "jobs" || planned["item_id"] != "a" {
		t.Fatalf("planned 内容不对: %#v", planned)
	}
	// dry-run 不能带 error：带 error 会让 Agent 走"失败重试"分支。
	if _, hasErr := got["error"]; hasErr {
		t.Fatalf("预演不应输出 error 字段: %#v", got)
	}
}

// TestWriteTableShowsDoctorFindings doctor 的价值在明细上，表格必须逐条列出。
func TestWriteTableShowsDoctorFindings(t *testing.T) {
	healthy := false
	f := skillResult{
		Status: "unhealthy", Total: 3, Held: 1, Healthy: &healthy,
		Findings: []finding{
			{Code: "stale_holder", Severity: "error", LockID: "deploy", Detail: "lease expired 2h ago"},
			{Code: "long_waiter", Severity: "warn", LockID: "deploy", Detail: "waiter agent-b queued 9m"},
		},
		Locks: []lockView{{LockID: "deploy", OwnerID: "agent-a", Status: "held", LockCount: 1, Version: 7,
			RemainingLease: "-2h0m0s"}},
	}
	var buf bytes.Buffer
	if err := writeTable(&buf, f); err != nil {
		t.Fatalf("writeTable: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"ERROR", "stale_holder", "error", "long_waiter", "warn", "deploy", "agent-a"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor 表格缺少 %q：\n%s", want, out)
		}
	}
}

// TestWriteTableShowsQueueItems 队列元素的 payload 必须能读出来（JSON 里被转义成一行）。
func TestWriteTableShowsQueueItems(t *testing.T) {
	f := skillResult{LockID: "jobs", Status: "peek", Items: []coordination.PendingItem{
		{ID: "build-42", Payload: `{"stage":"test"}`, ReadyAt: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)},
		{ID: "build-43", Held: true},
	}}
	var buf bytes.Buffer
	if err := writeTable(&buf, f); err != nil {
		t.Fatalf("writeTable: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"build-42", `{"stage":"test"}`, "2027-01-02T12:00:00Z", "build-43", "yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("队列表格缺少 %q：\n%s", want, out)
		}
	}
}

// TestWriteTableShowsProtoRecords proto 的分类结论必须一眼可读。
func TestWriteTableShowsProtoRecords(t *testing.T) {
	ok := false
	f := skillResult{
		Status: "unsafe", MutuallyExclusiveOK: &ok,
		ProtoRecords: []protoRecord{
			{State: protoStateZombie, LockID: "migrate", OwnerID: "agent-c", FencingToken: 12, ExpiredFor: "3h0m0s"},
			{State: protoStateHeld, LockID: "deploy", OwnerID: "agent-a", FencingToken: 5, RemainingLease: "20s"},
		},
	}
	var buf bytes.Buffer
	if err := writeTable(&buf, f); err != nil {
		t.Fatalf("writeTable: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"zombie", "migrate", "agent-c", "3h0m0s", "held", "deploy"} {
		if !strings.Contains(out, want) {
			t.Errorf("proto 表格缺少 %q：\n%s", want, out)
		}
	}
}

// TestWriteTableErrorLineIsFirst 失败时第一行就是错误原因：
// 排障时人是从上往下读的，把 ERROR 埋在表格末尾等于没报。
func TestWriteTableErrorLineIsFirst(t *testing.T) {
	f := skillResult{Success: false, Error: "lock not found", LockID: "ghost"}
	var buf bytes.Buffer
	if err := writeTable(&buf, f); err != nil {
		t.Fatalf("writeTable: %v", err)
	}
	first := strings.SplitN(buf.String(), "\n", 2)[0]
	if !strings.HasPrefix(first, "ERROR") || !strings.Contains(first, "lock not found") {
		t.Fatalf("首行应为 ERROR 行，实际 %q", first)
	}
}

// TestWriteTableEmptyResultSaysSo 空结果必须显式说明，不能只印一行 OK 让人以为没跑。
func TestWriteTableEmptyResultSaysSo(t *testing.T) {
	var buf bytes.Buffer
	if err := writeTable(&buf, skillResult{Success: true, Status: "healthy"}); err != nil {
		t.Fatalf("writeTable: %v", err)
	}
	if !strings.Contains(buf.String(), "no detail fields") {
		t.Fatalf("空结果应显式说明，实际:\n%s", buf.String())
	}
}

// TestDryRunFlagIsGroupLevel --dry-run 必须挂在 skills 组上：15 个子命令一处定义。
//
// 不能只查 Lookup 是否为 nil —— Cobra 的 Flags() 会把父级 persistent flag 合并进来，
// 每个子命令看上去都"有"这个 flag，于是这条断言永远成立、什么也测不到。
// 只有比对指针才能发现子命令自己又注册了一份：那种情况下二者互相遮蔽，
// `sweep --dry-run` 与 `--dry-run sweep` 落到不同的变量，正是预演最不该失效的场景。
func TestDryRunFlagIsGroupLevel(t *testing.T) {
	groupFlag := skillsCmd.PersistentFlags().Lookup("dry-run")
	if groupFlag == nil {
		t.Fatal("skills 组缺少 --dry-run")
	}
	for _, c := range skillsCmd.Commands() {
		if own := c.LocalNonPersistentFlags().Lookup("dry-run"); own != nil {
			t.Errorf("子命令 %s 自己注册了 --dry-run，会与组级 flag 遮蔽", c.Name())
		}
		if resolved := c.Flags().Lookup("dry-run"); resolved != groupFlag {
			t.Errorf("子命令 %s 解析到的 --dry-run 不是组级那一份（被遮蔽了）", c.Name())
		}
	}
}

// TestRateLimitTakeMatchesBetweenPlanAndRun 预演与真跑必须用同一个 take 值。
func TestRateLimitTakeMatchesBetweenPlanAndRun(t *testing.T) {
	cases := []struct {
		raw  int64
		want int64
	}{{0, 1}, {-3, 1}, {1, 1}, {5, 5}}
	for _, c := range cases {
		skillRateTake = c.raw
		if got := takeCount(); got != c.want {
			t.Errorf("takeCount(--take=%d) = %d，期望 %d", c.raw, got, c.want)
		}
	}
	skillRateTake = 0
}

// TestPlanResultHasNoVerdictFields 预演不该输出真跑才会有的判定字段，
// 否则脚本会把"swept=0"当成"清理过且没有积压"。
func TestPlanResultHasNoVerdictFields(t *testing.T) {
	res := planResult(skillResult{LockID: "orders"}, plannedAction{Action: actionRelease, Target: "orders"})
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, forbidden := range []string{"swept", "eligible", "healthy", "mutual_exclusion_safe"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("预演输出不应包含 %q: %s", forbidden, raw)
		}
	}
}
