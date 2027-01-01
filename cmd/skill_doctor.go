package cmd

// doctor：给锁集群做一次"体检"，输出诊断结论而不只是数据。
//
// observe 回答"现在有什么"，doctor 回答"现在有没有问题、问题在哪、该做什么"。
// 它把用户真正会踩的几类故障各自变成一条 finding：
//
//   - storage_capability  必备能力缺失（缺 CAS/可靠时间，互斥性根本不可靠）
//   - stale_holder        持有标记还在但租约早就过期（持有者崩了，没人释放）
//   - lease_starved       租约只剩不到一个续租间隔（看门狗跟不上，随时会被抢占）
//   - long_waiter         等待队列里排了太久（公平队列可能卡住，或有人在堵）
//   - stuck_write_intent  写意图登记太久了（登记者可能已经死了，写者会被一直挡）
//   - orphan_marker       墓碑上残留着清理标记但记录没被删掉（清理路径没跑完）
//
// 与 observe/sweep 一样只做一次 List + 一次 GetTime：诊断本身不能变成压力源。
// 命令是只读的，不改任何记录；建议的修复动作只写进 message 里由人决定。

import (
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	storage "github.com/storage-lock/go-storage"
	storage_lock "github.com/storage-lock/go-storage-lock"
)

var (
	skillDoctorPrefix string
	skillDoctorLimit  int
	skillDoctorWaiter string
	skillDoctorIntent string
)

// finding 是 doctor 的一条诊断结论。
type finding struct {
	// Code 是稳定的机器可读标识，Agent 按它分支，不要去解析 Detail 文本。
	Code string `json:"code"`
	// Severity 只有 info / warn / error 三档：error 表示互斥性可能已被破坏，
	// warn 表示活性或卫生问题，info 是背景说明。
	Severity string `json:"severity"`
	LockID   string `json:"lock_id,omitempty"`
	Detail   string `json:"detail"`
}

// 严重度三档。sweep 降级路径会在墓碑的 Extra 里写入清理标记，
// 记录本身留着等下一轮（或人工）删除。
const (
	severityInfo  = "info"
	severityWarn  = "warn"
	severityError = "error"
)

// doctorInput 是一次体检采集到的原始数据，与命令解耦，便于单测直接构造。
type doctorInput struct {
	StorageName  string
	Capabilities []storage.StorageCapability
	Missing      []storage.StorageCapability

	// Now 是存储侧时钟，所有时长都相对它计算。
	Now time.Time

	// Records 是本次 List 扫到的全部锁记录（含墓碑）。
	Records []*storage.LockInformation

	// WaiterAfter / IntentAfter 是两条老化阈值，超过即报警。
	WaiterAfter time.Duration
	IntentAfter time.Duration

	// Limit 限制逐锁明细条数（0 表示不限制）；计数始终精确。
	Limit int
}

// doctorReport 是体检结果，直接映射到 skills 的 JSON 契约。
type doctorReport struct {
	StorageName  string     `json:"storage_name,omitempty"`
	Capabilities []string   `json:"capabilities"`
	Missing      []string   `json:"missing_capabilities,omitempty"`
	Total        int        `json:"total"`
	Held         int        `json:"held"`
	Free         int        `json:"free"`
	Findings     []finding  `json:"findings"`
	Locks        []lockView `json:"locks"`
	Truncated    bool       `json:"truncated,omitempty"`
	Healthy      bool       `json:"healthy"`
	Message      string     `json:"message"`
}

// stringCaps 把能力位转成字符串切片，排序保证输出稳定可 diff。
func stringCaps(caps []storage.StorageCapability) []string {
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		out = append(out, string(c))
	}
	sort.Strings(out)
	return out
}

// diagnose 是 doctor 的核心：纯函数，输入采集数据、输出诊断结论。
//
// 严格只读、不依赖任何外部状态，因此可以完整单测。
func diagnose(in doctorInput) doctorReport {
	now := in.Now
	rep := doctorReport{
		StorageName:  in.StorageName,
		Capabilities: stringCaps(in.Capabilities),
		Missing:      stringCaps(in.Missing),
		Findings:     make([]finding, 0, 8),
	}

	for _, miss := range in.Missing {
		sev := severityError
		detail := "存储缺少必备能力 " + string(miss) + "：分布式锁的互斥性没有保障"
		if miss == storage.CapabilityReliableTime {
			detail += "（未注入外部 TimeProvider 时租约与过期判断不可信）"
		}
		rep.Findings = append(rep.Findings, finding{
			Code:     "storage_capability",
			Severity: sev,
			Detail:   detail,
		})
	}

	heldViews := make([]lockView, 0, len(in.Records))
	for _, info := range in.Records {
		if info == nil {
			continue
		}
		rep.Total++
		isHeld := info.LockCount > 0 && now.Before(info.LeaseExpireTime)
		if isHeld {
			rep.Held++
		} else {
			rep.Free++
		}

		view := lockView{
			LockID:           info.LockId,
			OwnerID:          info.OwnerId,
			Version:          info.Version,
			LockCount:        info.LockCount,
			ReadLock:         info.ReadLock,
			Waiters:          waiterViews(info.Waiters),
			WaiterCount:      len(info.Waiters),
			LockBeginTime:    info.LockBeginTime.UTC().Format(time.RFC3339Nano),
			LeaseExpireTime:  info.LeaseExpireTime.UTC().Format(time.RFC3339Nano),
			Extra:            metaSlice(info.Extra),
			WriteIntentOwner: info.WriteIntentOwner,
			Status:           "free",
		}
		if isHeld {
			view.Status = "held"
			view.FencingToken = info.Version
			remaining := info.LeaseExpireTime.Sub(now)
			view.RemainingLease = remaining.Round(time.Millisecond).String()
			if remaining < storage_lock.DefaultLeaseRefreshInterval {
				rep.Findings = append(rep.Findings, finding{
					Code:     "lease_starved",
					Severity: severityWarn,
					LockID:   info.LockId,
					Detail: "剩余租约 " + view.RemainingLease + " 小于一个续租间隔 " +
						storage_lock.DefaultLeaseRefreshInterval.String() +
						"：看门狗下一拍跟不上就会被抢占，持有者应尽快续租或收尾",
				})
			}
		} else {
			view.OwnerID = ""
		}

		// 僵尸：还标记着持有，但租约已过期。这不是"锁没了"，
		// 而是"记录没被释放"，新持有者要等到过期才能抢，期间队列全卡着。
		if info.LockCount > 0 && !info.LeaseExpireTime.IsZero() && !now.Before(info.LeaseExpireTime) {
			rep.Findings = append(rep.Findings, finding{
				Code:     "stale_holder",
				Severity: severityError,
				LockID:   info.LockId,
				Detail: "持有者 " + info.OwnerId + " 的租约已于 " +
					info.LeaseExpireTime.UTC().Format(time.RFC3339Nano) +
					" 过期但记录未释放：持有者很可能已崩溃，等待者会被卡住直到有人 sweep",
			})
		}

		if info.WriteIntentOwner != "" && !info.WriteIntentSince.IsZero() {
			age := now.Sub(info.WriteIntentSince)
			view.WriteIntentAge = age.Round(time.Millisecond).String()
			if in.IntentAfter > 0 && age >= in.IntentAfter {
				rep.Findings = append(rep.Findings, finding{
					Code:     "stuck_write_intent",
					Severity: severityWarn,
					LockID:   info.LockId,
					Detail: "写意图由 " + info.WriteIntentOwner + " 登记已 " + view.WriteIntentAge +
						"：登记者若已退出，新写者会被它一直挡住",
				})
			}
		}

		// 只有非 AtomicDelete 后端才会在墓碑上留清理标记；标记在但记录还在，
		// 说明上一轮 sweep 标记完没删掉（或还没到保留期），排障时要知道记录已被标记。
		if marker := info.Extra[sweepMarkerKey()]; marker != "" && info.LockCount == 0 {
			rep.Findings = append(rep.Findings, finding{
				Code:     "orphan_marker",
				Severity: severityInfo,
				LockID:   info.LockId,
				Detail:   "墓碑已在 " + marker + " 被标记清理，记录仍在：等待下一轮 sweep 或确认保留期",
			})
		}

		// 逐锁明细只列仍被持有的：体检明细要能一眼看出"谁在占着"，
		// 成百上千的已释放墓碑没有诊断价值，只在计数里体现。
		// 截断只影响明细列表，计数在循环外始终精确。
		if isHeld {
			if in.Limit <= 0 || len(heldViews) < in.Limit {
				heldViews = append(heldViews, view)
			} else {
				rep.Truncated = true
			}
		}
	}

	// 等待者老化：这里必须看全部记录（含已释放墓碑上的残余队列），
	// 因为"墓碑上还挂着等不到清理的等待者"恰恰是活锁的形状。
	if in.WaiterAfter > 0 {
		for _, info := range in.Records {
			if info == nil {
				continue
			}
			for _, w := range info.Waiters {
				if w.Since.IsZero() || now.Sub(w.Since) < in.WaiterAfter {
					continue
				}
				rep.Findings = append(rep.Findings, finding{
					Code:     "long_waiter",
					Severity: severityWarn,
					LockID:   info.LockId,
					Detail: "等待者 " + w.OwnerId + "（" + w.Mode + "）已等待 " +
						now.Sub(w.Since).Round(time.Millisecond).String() +
						"：排在它前面的持有者可能没在推进，或队列登记未被清理",
				})
			}
		}
	}

	rep.Locks = heldViews
	rep.Healthy = !hasSeverityAtLeast(rep.Findings, severityError)
	rep.Message = doctorMessage(rep)
	return rep
}

// hasSeverityAtLeast 判断是否存在不低于给定严重度的结论。
func hasSeverityAtLeast(findings []finding, sev string) bool {
	for _, f := range findings {
		if f.Severity == sev {
			return true
		}
	}
	return false
}

// doctorMessage 给一句话结论，避免调用方只看 findings 自行归纳。
func doctorMessage(rep doctorReport) string {
	var errors, warns, infos int
	for _, f := range rep.Findings {
		switch f.Severity {
		case severityError:
			errors++
		case severityWarn:
			warns++
		case severityInfo:
			infos++
		}
	}
	// 一条记录都没有、也没有任何结论时才说"没什么可查的"。
	// 存储能力缺失在空集群上同样要报出来，不能被空记录掩盖。
	if rep.Total == 0 && errors == 0 && warns == 0 && infos == 0 {
		return "nothing_to_check: 当前前缀下没有任何锁记录（集群空闲，或 --prefix 选错了命名空间）"
	}
	if errors == 0 && warns == 0 {
		return "healthy: " + itoaCount(rep.Total) + " record(s), " +
			itoaCount(rep.Held) + " held, 未发现需要处理的异常"
	}
	var b strings.Builder
	if errors > 0 {
		b.WriteString("unhealthy: ")
	} else {
		b.WriteString("degraded: ")
	}
	b.WriteString(itoaCount(errors))
	b.WriteString(" error / ")
	b.WriteString(itoaCount(warns))
	b.WriteString(" warn / ")
	b.WriteString(itoaCount(infos))
	b.WriteString(" info over ")
	b.WriteString(itoaCount(rep.Total))
	b.WriteString(" record(s), ")
	b.WriteString(itoaCount(rep.Held))
	b.WriteString(" held")
	return b.String()
}

// sweepMarkerKey 与 go-storage-lock 的清理标记保持一致。
//
// 该常量在核心库里是私有的，这里按契约硬编码并在测试里兜底：
// 一旦核心库改 key，doctor 会漏报 orphan_marker 而不是给出错误结论。
func sweepMarkerKey() string { return "storage-lock-sweep-cleaned" }

var skillDoctorCmd = &cobra.Command{
	Use:   "doctor [--prefix P] [--limit N] [--waiter-stale DURATION] [--intent-stale DURATION]",
	Short: "diagnose lock health: stale holders, starved leases, blocked waiters, capability gaps",
	Long: `Run a read-only health check over every lock record visible to this storage.

Unlike "observe" (which reports what exists), doctor reports what is WRONG and
what to do about it. Only one List + one GetTime are issued; nothing is modified.

Findings (stable "code" values, branch on them, not on "detail"):
  storage_capability   required capability missing (CAS / reliable time)
  stale_holder         still marked held but the lease expired long ago
  lease_starved        less than one refresh interval of lease left
  long_waiter          a waiter has queued longer than --waiter-stale
  stuck_write_intent   a write intent older than --intent-stale
  orphan_marker        tombstone already marked for cleanup but not removed

Severity: error breaks mutual exclusion, warn is liveness/hygiene, info is context.
The top-level "healthy" flag is false only when an error-severity finding exists.

Defaults: --waiter-stale 5m, --intent-stale 30s (one default refresh interval).
Both can be set to 0s to disable that check.

Examples:
  storage-lock-cli --storage=cloud skills doctor
  storage-lock-cli --storage=cloud skills doctor --prefix=queue-jobs- --waiter-stale=1m`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := skillContext(cmd)
		defer cancel()

		waiterAfter, err := waitDuration(skillDoctorWaiter)
		if err != nil {
			return emit(skillResult{}, err)
		}
		intentAfter, err := waitDuration(skillDoctorIntent)
		if err != nil {
			return emit(skillResult{}, err)
		}

		now, err := rootStorage.GetTime(ctx)
		if err != nil {
			return emit(skillResult{}, err)
		}

		input := doctorInput{
			StorageName:  rootStorage.GetName(),
			Capabilities: rootStorage.Capabilities(),
			Missing:      storage.CheckCapabilities(rootStorage),
			Now:          now,
			WaiterAfter:  waiterAfter,
			IntentAfter:  intentAfter,
			Limit:        skillDoctorLimit,
		}
		iter, err := storage_lock.ListLocks(ctx, rootStorage, skillDoctorPrefix)
		if err != nil {
			return emit(skillResult{}, err)
		}
		for iter.Next() {
			if info := iter.Value(); info != nil {
				input.Records = append(input.Records, info)
			}
		}

		report := diagnose(input)
		status := "healthy"
		if !report.Healthy {
			status = "unhealthy"
		}
		healthy := report.Healthy
		return emit(skillResult{
			Status:       status,
			StorageName:  report.StorageName,
			Capabilities: report.Capabilities,
			MissingCaps:  report.Missing,
			Total:        report.Total,
			Held:         report.Held,
			Free:         report.Free,
			Healthy:      &healthy,
			Findings:     report.Findings,
			Locks:        report.Locks,
			Truncated:    report.Truncated,
			Message:      report.Message,
		}, nil)
	},
}

func init() {
	skillDoctorCmd.Flags().StringVar(&skillDoctorPrefix, "prefix", "", "only locks whose id starts with this prefix")
	skillDoctorCmd.Flags().IntVar(&skillDoctorLimit, "limit", 50, "cap the held-lock detail list (0 = unlimited); counts stay exact")
	skillDoctorCmd.Flags().StringVar(&skillDoctorWaiter, "waiter-stale", "5m",
		"flag waiters queued longer than this (0s disables)")
	skillDoctorCmd.Flags().StringVar(&skillDoctorIntent, "intent-stale", "30s",
		"flag write intents registered longer ago than this (0s disables)")
	skillsCmd.AddCommand(skillDoctorCmd)
}
