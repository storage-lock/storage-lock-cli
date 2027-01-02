package cmd

// sweep：清理锁存储里的陈旧记录。
//
// 锁记录在释放后不会物理删除（删掉会让 fencing token 回到 1，产生 ABA），
// 所以释放写的是"墓碑"（lock_count=0、版本 +1）。代价是记录只增不减；
// 另外，持有者崩溃/被抢占后再没人释放的记录会一直标记为"持有"，永久占库。
//
// 默认行为刻意保守：
//   - 只删"已释放且最后一次变更早于保留期"的墓碑；
//   - 持有中的记录（lock_count>0）一律跳过，哪怕租约早已过期；
//   - 时间基准用存储时间，不用本机时钟。
//
// --stale 是运维手动动作：额外清理"仍标记为持有、但租约过期超过该窗口"的僵尸。
// 它不能挂到自动后台任务上——一旦时钟被校正，可能把刚续租的记录误判成僵尸。

import (
	"errors"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	storage_lock "github.com/storage-lock/go-storage-lock"
)

var (
	skillSweepRetention string
	skillSweepBatch     int
	skillSweepStale     string
)

var skillSweepCmd = &cobra.Command{
	Use:   "sweep [--retention 720h] [--stale 1h] [--batch N]\n  storage-lock-cli --storage=X skills --dry-run sweep   # preview",
	Short: "delete stale lock records (tombstones and, optionally, zombies)",
	Long: `Remove old records so the backing storage does not grow forever.

By default only already-released tombstones (lock_count=0) older than the
retention period are deleted. Records still marked as held (lock_count>0) are
NEVER touched, even if the lease expired long ago — deleting one that is
actually held would roll the fencing token backwards.

  --retention 720h   keep released tombstones for this long (default 30 days)
  --stale 1h         ALSO delete zombie records: still marked held but whose
                     lease expired more than this long ago (owner died or was
                     preempted and never released). Manual operation only.
  --batch 500        delete at most N records per run (0 = unlimited)
  --dry-run          (on the "skills" group) report what would be deleted; change nothing

Output fields:
  swept          records actually deleted
  eligible       records that matched the rules (including batch-truncated ones)
  skipped_held   records skipped because they are still held
  failed         deletions that lost a race (record changed); harmless, retried next run
  truncated      true when the batch cap was hit and work remains
  stale          zombie records matched by --stale
  ids            lock ids deleted (or that would be, under --dry-run)

Always preview first (--dry-run sits on the skills group, before the subcommand):
  storage-lock-cli --storage=cloud skills --dry-run sweep
  storage-lock-cli --storage=cloud skills --dry-run sweep --stale=1h`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := skillContext(cmd)
		defer cancel()

		// dry-run 只有一个真源：skills 组上的 --dry-run。
		// 早先 sweep 自带一个同名 flag，两个 flag 各自为政时
		// `skills --dry-run sweep` 会被静默忽略——正是 --dry-run 最不该失效的场景。
		dryRun := dryRunEnabled()
		opts := storage_lock.SweepOptions{
			BatchSize: skillSweepBatch,
			DryRun:    dryRun,
		}
		if skillSweepRetention != "" {
			d, err := waitDuration(skillSweepRetention)
			if err != nil {
				return emit(skillResult{}, err)
			}
			// 核心库把 Retention==0 当作"未设置，用默认 30 天"，
			// 但运维写 `--retention=0s` 的意思是"现在就能删"，不是"用默认"。
			// 这里翻成 1ns：等价于"只要已释放且时间早于现在"就删。
			if d == 0 {
				d = time.Nanosecond
			}
			opts.Retention = d
		}

		var (
			res storage_lock.SweepResult
			err error
		)
		if skillSweepStale != "" {
			window, derr := waitDuration(skillSweepStale)
			if derr != nil {
				return emit(skillResult{}, derr)
			}
			if window <= 0 {
				return emit(skillResult{}, errBadStaleWindow(skillSweepStale))
			}
			res, err = storage_lock.SweepStale(ctx, rootStorage, opts, window)
		} else {
			res, err = storage_lock.Sweep(ctx, rootStorage, opts)
		}
		if err != nil {
			return emit(skillResult{}, err)
		}

		status := "swept"
		switch {
		case dryRun:
			// 与其余 skills 子命令统一：预演的词只有一个，脚本不用记两套。
			status = planStatus
		case res.Empty():
			status = "nothing_to_do"
		}
		return emit(skillResult{
			Status:      status,
			DryRun:      dryRun,
			Swept:       res.Swept,
			Eligible:    res.Eligible,
			SkippedHeld: res.SkippedHeld,
			Failed:      res.Failed,
			Truncated:   res.Truncated,
			Stale:       res.Stale,
			IDs:         res.IDs,
			Duration:    res.Duration.Round(time.Millisecond).String(),
			Message:     sweepSummary(res, dryRun),
		}, nil)
	},
}

func sweepSummary(res storage_lock.SweepResult, dryRun bool) string {
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	msg := itoaCount(res.Swept) + " record(s) " + verb
	// Eligible 大于已删有两种来源：dry-run（一条没删）与批次截断。
	// 只有后者才该说"批次上限"，否则会误导运维以为积压没清完。
	if res.Truncated {
		msg += " (" + itoaCount(res.Eligible) + " eligible, batch cap reached)"
	} else if dryRun && res.Eligible > 0 {
		msg += " (" + itoaCount(res.Eligible) + " eligible, preview only)"
	}
	if res.SkippedHeld > 0 {
		msg += "; " + itoaCount(res.SkippedHeld) + " still held, kept"
	}
	if res.Stale > 0 {
		msg += "; " + itoaCount(res.Stale) + " zombie(s) matched"
	}
	if res.Failed > 0 {
		msg += "; " + itoaCount(res.Failed) + " lost a race (retried next run)"
	}
	return msg
}

func errBadStaleWindow(raw string) error {
	return errors.New("--stale must be a positive duration (e.g. 1h), got " + strconv.Quote(raw))
}

func init() {
	skillSweepCmd.Flags().StringVar(&skillSweepRetention, "retention", "",
		"keep released tombstones for this long (e.g. 720h; default 30 days)")
	skillSweepCmd.Flags().StringVar(&skillSweepStale, "stale", "",
		"ALSO delete zombies whose lease expired longer ago than this (manual only, e.g. 1h)")
	skillSweepCmd.Flags().IntVar(&skillSweepBatch, "batch", 0, "delete at most N records (0 = package default)")
	skillsCmd.AddCommand(skillSweepCmd)
}
