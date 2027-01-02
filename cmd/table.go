package cmd

// skills 命令的 --output=table：人读的明细表。
//
// 为什么值得单独做：doctor / observe / proto 三个命令的核心价值在**明细**
// （哪把锁有问题、哪个 waiter 卡住了、哪条记录是僵尸）。JSON 是给 Agent 的，
// 而人是盯着终端排障的——嵌套 JSON 在这个场景里几乎没法读。
//
// 硬约束：表格模式只改**显示**，不改任何判定；所有数字仍来自同一个 skillResult，
// 因此"表里看到的问题"与"JSON 里看到的问题"永远不可能对不上。

import (
	"fmt"
	"io"
	"strings"
)

// writeTable 把 skills 结果渲染成表。返回 writer 上的错误（供 emit 透传给 RunE）。
func writeTable(w io.Writer, f skillResult) error {
	line := func(format string, args ...any) {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}

	// 首行是结论行：排障时第一眼要看到的就是"到底有没有问题"。
	if f.DryRun {
		line("DRY-RUN  status=%s  %s", f.Status, f.Message)
	} else if f.Success {
		line("OK       %s%s", f.Status, summarySuffix(f.Message))
	} else {
		line("ERROR    %s%s", f.Error, summarySuffix(f.Message))
	}
	if f.LockID != "" {
		line("lock=%s owner=%s token=%d", f.LockID, f.OwnerID, f.FencingToken)
	}

	if f.Planned != nil {
		p := *f.Planned
		line("")
		line("ACTION\tTARGET\tOWNER\tITEM\tNOTE")
		line("%-10s\t%s\t%s\t%s\t%s", p.Action, p.Target, orDash(p.Owner), orDash(p.ItemID), p.Note)
	}

	if len(f.Locks) > 0 {
		line("")
		line("%-32s %-6s %-6s %-24s %5s %7s %-10s %s",
			"LOCK_ID", "STATUS", "MODE", "OWNER", "COUNT", "VERSION", "LEASE", "WAITERS")
		for _, l := range f.Locks {
			mode := "exclusive"
			if l.ReadLock {
				mode = "shared"
			}
			waiters := "-"
			if l.WaiterCount > 0 {
				waiters = itoaCount(l.WaiterCount)
			}
			line("%-32s %-6s %-6s %-24s %5d %7d %-10s %s",
				l.LockID, l.Status, mode, orDash(l.OwnerID), l.LockCount, l.Version,
				orDash(l.RemainingLease), waiters)
		}
	}

	if len(f.Findings) > 0 {
		line("")
		line("%-8s %-20s %-32s %s", "SEVERITY", "CODE", "LOCK_ID", "DETAIL")
		for _, fd := range f.Findings {
			line("%-8s %-20s %-32s %s", fd.Severity, fd.Code, orDash(fd.LockID), fd.Detail)
		}
	}

	if len(f.ProtoRecords) > 0 {
		line("")
		line("%-10s %-32s %-24s %7s %-10s %s", "STATE", "LOCK_ID", "OWNER", "TOKEN", "EXPIRED", "WAITERS")
		for _, r := range f.ProtoRecords {
			w := "-"
			if r.Waiters > 0 {
				w = itoaCount(r.Waiters)
			}
			line("%-10s %-32s %-24s %7d %-10s %s",
				string(r.State), r.LockID, orDash(r.OwnerID), r.FencingToken, orDash(r.ExpiredFor), w)
		}
	}

	if len(f.Items) > 0 {
		line("")
		line("%-32s %-6s %-30s %s", "ITEM_ID", "HELD", "READY_AT", "PAYLOAD")
		for _, it := range f.Items {
			held := "no"
			if it.Held {
				held = "yes"
			}
			ready := "-"
			if !it.ReadyAt.IsZero() {
				ready = it.ReadyAt.UTC().Format("2006-01-02T15:04:05Z")
			}
			line("%-32s %-6s %-30s %s", it.ID, held, ready, it.Payload)
		}
	}

	if len(f.Waiters) > 0 {
		line("")
		line("%-24s %-6s %s", "WAITER", "MODE", "SINCE")
		for _, wa := range f.Waiters {
			line("%-24s %-6s %s", wa.OwnerID, wa.Mode, orDash(wa.Since))
		}
	}

	// 没有任何明细时补一行说明：空表最容易让人以为"命令没跑"。
	if f.Planned == nil && len(f.Locks) == 0 && len(f.Findings) == 0 &&
		len(f.Items) == 0 && len(f.Waiters) == 0 && f.ProtoRecords == nil && f.Message == "" {
		line("\n(no detail fields for this command)")
	}
	return nil
}

func summarySuffix(msg string) string {
	if msg == "" {
		return ""
	}
	return "  — " + msg
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
