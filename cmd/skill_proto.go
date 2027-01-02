package cmd

// skills proto：把每一条锁记录归类成"现在安不安全"的语义状态。
//
// 与 observe / doctor 的分工：
//   - observe 回答"现在有什么"（一次性快照 + 分组计数）；
//   - doctor 回答"哪里不健康、该做什么"（体检结论）；
//   - proto 回答"此刻动手安不安全"——一个布尔字段，外加每条记录的归类。
//
// 关键约束（写在这里是为了避免以后有人"顺手加个字段"把它做成假数据）：
//   1. 所有数字都来自一次 GetTime + 一次 List，没有本地计数缓存、没有进程内累加。
//      同一时刻两个人跑 proto 得到同一个结论。
//   2. 归类是纯函数，输入（记录集合 + 现在 + 僵尸阈值）决定输出，便于单测与复现。
//   3. 输出直接可分支。Agent 先看 mutual_exclusion_safe，再看 proto_records 找具体是谁。
//
// 为什么这不是"服务端指标"：go-remote-storage/metrics 统计请求与延迟（运维视角），
// proto 统计记录语义（Agent 视角）。两者不对立，只是回答不同问题。

import (
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	storage "github.com/storage-lock/go-storage"
	storage_lock "github.com/storage-lock/go-storage-lock"
)

// protoState 是一条记录在给定时刻的语义状态。
type protoState string

const (
	// protoStateHeld 表示租约未过期且仍被占用——现在动它会互相阻塞。
	protoStateHeld protoState = "held"
	// protoStateZombie 表示记录仍写着"持有"但租约已过期超过阈值——持有者可能崩了。
	// 这是唯一会破坏互斥性的状态：别人可以合法抢到，旧持有者却还以为什么都没发生。
	protoStateZombie protoState = "zombie"
	// protoStateTombstone 表示已释放（LockCount==0），记录只是还没被保留期清理掉。
	protoStateTombstone protoState = "tombstone"
)

// protoRecord 是一条记录的归类结果。
type protoRecord struct {
	State            protoState      `json:"state"`
	LockID           string          `json:"lock_id"`
	OwnerID          string          `json:"owner_id,omitempty"`
	FencingToken     storage.Version `json:"fencing_token"`
	RemainingLease   string          `json:"remaining_lease,omitempty"`
	ExpiredFor       string          `json:"expired_for,omitempty"`
	Waiters          int             `json:"waiters,omitempty"`
	WriteIntentOwner string          `json:"write_intent_owner,omitempty"`
}

// protoCounts 是分状态的计数。它们始终精确，不受 --limit 影响。
type protoCounts struct {
	Total     int `json:"total"`
	Held      int `json:"held"`
	Zombie    int `json:"zombie"`
	Tombstone int `json:"tombstone"`
}

// protoSnapshot 是 proto 的完整结果。
type protoSnapshot struct {
	Counts              protoCounts   `json:"counts"`
	Records             []protoRecord `json:"records,omitempty"`
	MutualExclusionSafe bool          `json:"mutual_exclusion_safe"`
	Message             string        `json:"message"`
}

// classifyProtoRecords 把记录集合归类成快照。纯函数，便于单测。
//
// zombieAfter 是"过期多久才算僵尸"的阈值：刚过期几秒的记录可能只是看门狗还没跑完
// 一轮续租，报成僵尸会造成误报。0 表示任何过期都算。
//
// limit 只截断逐条明细，counts 永远统计全部记录。
func classifyProtoRecords(records []*storage.LockInformation, now time.Time, zombieAfter time.Duration, limit int) protoSnapshot {
	snap := protoSnapshot{
		Records:             make([]protoRecord, 0, len(records)),
		MutualExclusionSafe: true,
	}
	for _, info := range records {
		if info == nil {
			continue
		}
		state := protoClassify(info, now, zombieAfter)
		snap.Counts.Total++
		switch state {
		case protoStateHeld:
			snap.Counts.Held++
		case protoStateZombie:
			snap.Counts.Zombie++
			snap.MutualExclusionSafe = false
		case protoStateTombstone:
			snap.Counts.Tombstone++
		}
		if limit > 0 && len(snap.Records) >= limit {
			continue
		}
		rec := protoRecord{
			State:            state,
			LockID:           info.LockId,
			FencingToken:     info.Version,
			Waiters:          len(info.Waiters),
			WriteIntentOwner: info.WriteIntentOwner,
		}
		switch state {
		case protoStateHeld:
			rec.OwnerID = info.OwnerId
			if !info.LeaseExpireTime.IsZero() {
				rec.RemainingLease = info.LeaseExpireTime.Sub(now).Round(time.Millisecond).String()
			}
		case protoStateZombie:
			rec.OwnerID = info.OwnerId
			if !info.LeaseExpireTime.IsZero() {
				rec.ExpiredFor = now.Sub(info.LeaseExpireTime).Round(time.Millisecond).String()
			}
		}
		snap.Records = append(snap.Records, rec)
	}
	sort.Slice(snap.Records, func(i, j int) bool { return snap.Records[i].LockID < snap.Records[j].LockID })
	snap.Message = protoSummary(snap.Counts)
	return snap
}

// protoClassify 判定单条记录的状态。
//
// 顺序很重要：先判"仍在有效期内"（held），再判"已过期多久"，
// 最后剩下 LockCount==0 的一律是墓碑。
func protoClassify(info *storage.LockInformation, now time.Time, zombieAfter time.Duration) protoState {
	if info.LockCount > 0 && !info.LeaseExpireTime.IsZero() && now.Before(info.LeaseExpireTime) {
		return protoStateHeld
	}
	if info.LockCount > 0 {
		// LockCount>0 但租约已过（或时间戳为零，无法证明有效）：
		// 过期超过阈值才报僵尸，否则按"仍被占用"处理（宽限期）。
		if info.LeaseExpireTime.IsZero() {
			return protoStateZombie
		}
		if now.Sub(info.LeaseExpireTime) >= zombieAfter {
			return protoStateZombie
		}
		return protoStateHeld
	}
	return protoStateTombstone
}

// protoSummary 给出人可读的一句话结论，并把"该做什么"直接写进去。
func protoSummary(c protoCounts) string {
	var b strings.Builder
	b.WriteString(itoaCount(c.Total))
	b.WriteString(" record(s): ")
	b.WriteString(itoaCount(c.Held))
	b.WriteString(" held / ")
	b.WriteString(itoaCount(c.Zombie))
	b.WriteString(" zombie / ")
	b.WriteString(itoaCount(c.Tombstone))
	b.WriteString(" tombstone")
	switch {
	case c.Total == 0:
		b.WriteString("; cluster is idle (or --prefix picked the wrong namespace)")
	case c.Zombie > 0:
		b.WriteString("; zombies present: mutual exclusion may be broken, run `skills sweep --stale` before acting")
	default:
		b.WriteString("; no zombies, mutual exclusion holds for every visible record")
	}
	return b.String()
}

var (
	skillProtoPrefix string
	skillProtoAfter  string
	skillProtoLimit  int
)

var skillProtoCmd = &cobra.Command{
	Use:   "proto [--prefix P] [--zombie-after 10m] [--limit N]",
	Short: "Classify every lock record as held / zombie / tombstone and say whether it is safe to act",
	Long: `Classify every visible lock record into three semantic states in one List pass.

  held       lease still valid and occupied; touching it now will block
  zombie     still marked occupied but the lease expired longer than --zombie-after
             (the owner died without releasing). This is the only state that
             breaks mutual exclusion: someone else may already hold the slot.
  tombstone  released (lock_count 0), waiting only for retention cleanup

The top-level "mutual_exclusion_safe" is false iff any zombie exists. Counts are
always exact; --limit only caps the per-record list.

Why this exists: observe tells you what is there, doctor tells you whether it is
unhealthy, proto tells you whether it is SAFE to act right now, in one field.

Examples:
  storage-lock-cli --storage=cloud skills proto
  storage-lock-cli --storage=cloud skills proto --prefix=queue-jobs- --zombie-after=1m`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := skillContext(cmd)
		defer cancel()

		zombieAfter, err := waitDuration(skillProtoAfter)
		if err != nil {
			return emit(skillResult{}, err)
		}

		now, err := rootStorage.GetTime(ctx)
		if err != nil {
			return emit(skillResult{}, err)
		}
		iter, err := storage_lock.ListLocks(ctx, rootStorage, skillProtoPrefix)
		if err != nil {
			return emit(skillResult{}, err)
		}
		records := make([]*storage.LockInformation, 0, 32)
		for iter.Next() {
			if info := iter.Value(); info != nil {
				records = append(records, info)
			}
		}

		snap := classifyProtoRecords(records, now, zombieAfter, skillProtoLimit)
		status := "safe"
		if !snap.MutualExclusionSafe {
			status = "unsafe"
		}
		return emit(skillResult{
			Status:              status,
			Total:               snap.Counts.Total,
			Held:                snap.Counts.Held,
			Free:                snap.Counts.Tombstone,
			Zombie:              snap.Counts.Zombie,
			MutuallyExclusiveOK: &snap.MutualExclusionSafe,
			ProtoCounts:         &snap.Counts,
			ProtoRecords:        snap.Records,
			Message:             snap.Message,
		}, nil)
	},
}

func init() {
	skillProtoCmd.Flags().StringVar(&skillProtoPrefix, "prefix", "", "only locks whose id starts with this prefix")
	skillProtoCmd.Flags().StringVar(&skillProtoAfter, "zombie-after", "10m",
		"treat an expired lease as a zombie only if it expired longer ago than this (0s = any expiry)")
	skillProtoCmd.Flags().IntVar(&skillProtoLimit, "limit", 50, "cap the per-record list (0 = unlimited); counts stay exact")
	skillsCmd.AddCommand(skillProtoCmd)
}
