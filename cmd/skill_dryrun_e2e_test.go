package cmd

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// runCLI 真跑一次根命令，把 stdout 抓回来。
//
// 端到端测试不能用内存存储：每次 Execute 都会新建一份 storage，
// 上一轮写下的锁在下一轮就消失了，"先真跑再预演"这种场景根本复现不了。
// 所以统一用 sqlite3 + 临时文件，让两次调用看到同一份数据。
func runCLI(t *testing.T, dsn string, args ...string) string {
	t.Helper()
	resetCLIState()
	storageName = "sqlite3"
	outputFormat = "json"
	if dsn != "" {
		// --dsn 走 flag 解析会被 rootCmd 记住上一次的值，这里直接写变量最稳。
		rootCmd.PersistentFlags().Set("dsn", dsn)
	}

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	rootCmd.SetArgs(args)
	rootCmd.SetOut(w)
	rootCmd.SetErr(w)
	execErr := rootCmd.Execute()

	_ = w.Close()
	os.Stdout = old
	out := <-done
	if execErr != nil {
		// emit 会把错误也写进 stdout，这里只补一句便于定位，不改变断言口径。
		t.Logf("execute %v: %v", args, execErr)
	}
	return out
}

// resetCLIState 清掉上一轮残留的 flag 变量，避免测试之间互相污染。
func resetCLIState() {
	skillDryRun = false
	skillLockID, skillLockOwner, skillLockTTL, skillLockMeta = "", "", "30s", nil
	skillLockWait, skillLockFair = false, false
	skillRenewID, skillRenewOwner, skillRenewTTL = "", "", "30s"
	skillUnlockID, skillUnlockOwner = "", ""
	skillQueueID, skillQueueTTL, skillQueuePayload = "", "30s", ""
	skillQueuePushID, skillQueueItemID = "", ""
	skillQueuePeek, skillQueueClaim, skillQueueWait = false, false, ""
	skillSweepRetention, skillSweepStale = "", ""
	skillSemaphoreID, skillSemaphoreTTL, skillSemaphoreOwner, skillSemaphoreHold = "", "30s", "", ""
	skillSemaphoreCap = 0
	skillSemRelID, skillSemRelSlot, skillSemRelOwner = "", "", ""
	skillElectionID, skillElectionTTL, skillElectionOwner, skillElectionHold = "", "30s", "", ""
	outputFormat = "json"
}

func sqliteDSNForTest(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "e2e.db")
}

// assertJSON 解析单行 JSON 输出，顺带保证 stdout 只有一行（多行会让脚本取错行）。
func assertJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(out)
	var got map[string]any
	if err := json.Unmarshal([]byte(trimmed), &got); err != nil {
		t.Fatalf("输出不是单行 JSON: %v\n原始输出:\n%s", err, out)
	}
	return got
}

// TestE2ELockThenDryRunReenter 端到端：先真跑持锁，再预演同一 owner 重入。
//
// 这条链路覆盖了最容易出错的地方 —— 预演读到的是真实存储里的锁，
// 而不是"默认当作空闲"。
func TestE2ELockThenDryRunReenter(t *testing.T) {
	dsn := sqliteDSNForTest(t)

	got := assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=orders", "--owner=agent-a"))
	if got["status"] != "held" {
		t.Fatalf("真跑应持锁，实际 %#v", got)
	}
	if got["fencing_token"] != float64(1) {
		t.Fatalf("首个令牌应为 1，实际 %#v", got["fencing_token"])
	}

	got = assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "lock", "--id=orders", "--owner=agent-a"))
	if got["dry_run"] != true || got["status"] != planStatus {
		t.Fatalf("预演必须带 dry_run=true / status=planned，实际 %#v", got)
	}
	note := got["planned"].(map[string]any)["note"].(string)
	if !strings.Contains(note, "reenter") && !strings.Contains(note, "stays 1") {
		t.Errorf("同一 owner 重入应说明令牌不变，实际 note=%q", note)
	}
	// 预演不能真的改动存储：令牌必须还是 1。
	got = assertJSON(t, runCLI(t, dsn, "skills", "status", "--id=orders"))
	if got["fencing_token"] != float64(1) || got["owner_id"] != "agent-a" {
		t.Fatalf("预演改动了存储：%#v", got)
	}
}

// TestE2EDryRunReportsContention 被别人持有时，预演必须说清"真跑会失败"，而不是含糊其辞。
func TestE2EDryRunReportsContention(t *testing.T) {
	dsn := sqliteDSNForTest(t)
	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=queue", "--owner=agent-a"))

	got := assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "lock", "--id=queue", "--owner=agent-b"))
	note := got["planned"].(map[string]any)["note"].(string)
	if !strings.Contains(note, "FAIL") || !strings.Contains(note, "agent-a") {
		t.Fatalf("应说明真跑会失败并点名当前持有者，实际 note=%q", note)
	}

	// 真跑确实失败（BUSY），预演的结论与真跑一致。
	got = assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=queue", "--owner=agent-b"))
	if got["status"] != "busy" {
		t.Fatalf("真跑应为 busy，实际 %#v", got)
	}
}

// TestE2EUnlockDryRunThenReal 解锁预演与真跑结论一致。
func TestE2EUnlockDryRunThenReal(t *testing.T) {
	dsn := sqliteDSNForTest(t)
	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=deploy", "--owner=agent-a"))

	got := assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "unlock", "--id=deploy", "--owner=agent-a"))
	if got["status"] != planStatus {
		t.Fatalf("预演 status 应为 planned，实际 %#v", got)
	}
	note := got["planned"].(map[string]any)["note"].(string)
	if !strings.Contains(note, "succeed") {
		t.Fatalf("owner 正确时应说明真跑会成功，实际 note=%q", note)
	}

	// 持有者不对时，预演说 FAIL，真跑也确实失败。
	got = assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "unlock", "--id=deploy", "--owner=agent-z"))
	if note := got["planned"].(map[string]any)["note"].(string); !strings.Contains(note, "FAIL") {
		t.Fatalf("owner 不符时应提示 FAIL，实际 note=%q", note)
	}
	got = assertJSON(t, runCLI(t, dsn, "skills", "unlock", "--id=deploy", "--owner=agent-z"))
	if s, _ := got["success"].(bool); s {
		t.Fatalf("非持有者解锁应失败，实际 %#v", got)
	}
}

// TestE2EQueueDryRunPushIsNoop 预演 push 不写入任何东西。
func TestE2EQueueDryRunPushIsNoop(t *testing.T) {
	dsn := sqliteDSNForTest(t)

	got := assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "queue", "--id=jobs", "--push", "--item=build-42"))
	if got["dry_run"] != true || got["status"] != planStatus {
		t.Fatalf("预演应返回 planned，实际 %#v", got)
	}

	got = assertJSON(t, runCLI(t, dsn, "skills", "queue", "--id=jobs", "--peek"))
	if c, _ := got["total"].(float64); c != 0 {
		t.Fatalf("预演不该入队，peek 却发现 %v 条", c)
	}
}

// TestE2EDryRunTableOutput 表格模式在预演与真跑两条路上都要生效。
func TestE2EDryRunTableOutput(t *testing.T) {
	dsn := sqliteDSNForTest(t)

	out := runCLI(t, dsn, "--output=table", "skills", "--dry-run", "queue", "--id=jobs", "--push", "--item=a")
	if !strings.Contains(out, "DRY-RUN") || !strings.Contains(out, "push") {
		t.Fatalf("表格模式预演输出不对:\n%s", out)
	}

	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=tbl", "--owner=agent-t"))
	out = runCLI(t, dsn, "--output=table", "skills", "doctor")
	if !strings.Contains(out, "OK") && !strings.Contains(out, "ERROR") {
		t.Fatalf("doctor 表格缺少结论行:\n%s", out)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Fatalf("--output=table 不该输出 JSON:\n%s", out)
	}
}

// TestE2ESweepDryRunDoesNotSweep 预演清理不删记录：真跑前是 1 条，预演后仍是 1 条。
func TestE2ESweepDryRunDoesNotSweep(t *testing.T) {
	dsn := sqliteDSNForTest(t)
	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=stale-one", "--owner=agent-a"))

	got := assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "sweep"))
	if got["dry_run"] != true {
		t.Fatalf("sweep 预演应带 dry_run，实际 %#v", got)
	}

	got = assertJSON(t, runCLI(t, dsn, "skills", "status", "--id=stale-one"))
	if got["status"] != "held" {
		t.Fatalf("预演不该删除记录，实际 %#v", got)
	}
}

// TestE2ESemaphoreDryRunCountsRealSlots 预演必须按真跑的 slot 命名去读：
// 报的 slot_id 与"还有几个空位"要和真跑一致，否则预演等于瞎说。
func TestE2ESemaphoreDryRunCountsRealSlots(t *testing.T) {
	dsn := sqliteDSNForTest(t)

	got := assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "semaphore", "--id=pool", "--capacity=2"))
	if got["slot_id"] != "pool/permit/0" || got["free_count"] != float64(2) {
		t.Fatalf("空池预演应指向 slot 0 且 2 个空位，实际 %#v", got)
	}

	// 真占掉 slot 0（permit 会随进程退出释放，所以直接用 lock 占住）。
	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=pool/permit/0", "--owner=hold-x", "--ttl=60s"))

	got = assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "semaphore", "--id=pool", "--capacity=2"))
	if got["slot_id"] != "pool/permit/1" || got["free_count"] != float64(1) {
		t.Fatalf("slot 0 被占后应指向 slot 1 且剩 1 个空位，实际 %#v", got)
	}
	note := got["planned"].(map[string]any)["note"].(string)
	if !strings.Contains(note, "hold-x") {
		t.Fatalf("应点名占用者便于排障，实际 note=%q", note)
	}

	// 全占满时真跑会 no_permit，预演必须提前说出来。
	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=pool/permit/1", "--owner=hold-y", "--ttl=60s"))
	got = assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "semaphore", "--id=pool", "--capacity=2"))
	if note := got["planned"].(map[string]any)["note"].(string); !strings.Contains(note, "no_permit") {
		t.Fatalf("满池时应预告 no_permit，实际 note=%q", note)
	}
	got = assertJSON(t, runCLI(t, dsn, "skills", "semaphore", "--id=pool", "--capacity=2"))
	if got["status"] != "no_permit" {
		t.Fatalf("真跑应为 no_permit（与预演一致），实际 %#v", got)
	}
}

// TestE2ELeaderElectionDryRunWritesNothing 预演参选绝不能真的抢到领导权。
func TestE2ELeaderElectionDryRunWritesNothing(t *testing.T) {
	dsn := sqliteDSNForTest(t)

	got := assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "leader-election", "--id=seat", "--owner=agent-a"))
	if got["status"] != planStatus {
		t.Fatalf("预演应返回 planned，实际 %#v", got)
	}
	if note := got["planned"].(map[string]any)["note"].(string); !strings.Contains(note, "win the election") {
		t.Fatalf("空位时应预告会当选，实际 note=%q", note)
	}

	// 关键断言：预演没有在存储里留下任何东西。
	got = assertJSON(t, runCLI(t, dsn, "skills", "status", "--id=seat"))
	if got["status"] != "free" {
		t.Fatalf("预演不该抢到领导权，status 实际 %#v", got)
	}

	// 注意：真跑 leader-election 退出时会主动 resign（skill_coordination.go 里的 defer），
	// 所以"真跑一次再预演"看不到占位。要构造席位被占，得用 lock 把它钉住。
	assertJSON(t, runCLI(t, dsn, "skills", "lock", "--id=seat", "--owner=agent-a", "--ttl=60s"))
	got = assertJSON(t, runCLI(t, dsn, "skills", "--dry-run", "leader-election", "--id=seat", "--owner=agent-b"))
	if note := got["planned"].(map[string]any)["note"].(string); !strings.Contains(note, "follower") {
		t.Fatalf("席位被占时应预告 follower，实际 note=%q", note)
	}
}

var _ = cobra.NoArgs
