package cmd

// skills 子命令的 --dry-run：给出"如果真跑会写什么"，但不写存储。
//
// 为什么需要它：Agent 在自动化里最怕的两件事是
//  1. 一条破坏性命令跑下去把别人的锁/队列项删掉，事后才发现 owner 传错了；
//  2. 为了试探而先真跑一次，把状态搞脏。
// 所以这里的约定是"**计划与真跑同一套分支**"：dry-run 走完与真跑完全相同的
// 前置校验、身份校验、可见性判断，只是在最后一个写操作前停下，把本来要写的
// 动作（含 lock_id / action / owner / item_id）结构化输出。
//
// 一条硬约束：dry-run 输出里 success 恒为 true、status 恒为 "planned"，
// 且 planned 字段恒在——调用方读 `planned` 就知道这是预演而不是结果，
// 不会因为 success:true 误以为"已经删掉了"。

import (
	"encoding/json"
	"os"
)

// plannedAction 是一次"将要执行的写操作"的结构化描述。
//
// action 用稳定动词（release / complete / abort / ack / push ...），
// 与 skills 真跑时返回的 status 词汇错开一个量级，
// 这样脚本可以用同一个字段区分"计划"与"结果"。
type plannedAction struct {
	// Action 是稳定标识；不同命令复用同一批动词，便于脚本做统一审计。
	Action string `json:"action"`
	// Target 是被写的目标（锁 id / 队列 id / slot），始终存在：
	// 计划里没有目标是最可疑的情况，宁可报错也不要输出一条空动作。
	Target string `json:"target"`
	// Owner 只在动作与身份绑定时出现（release / complete / ack ...）。
	Owner string `json:"owner,omitempty"`
	// ItemID 只在队列类命令出现。
	ItemID string `json:"item_id,omitempty"`
	// Note 是人可读的一句话，说明为什么这一步会成功/会失败。
	Note string `json:"note,omitempty"`
}

// printPlan 输出 dry-run 的 JSON 并返回错误（供 RunE 设置退出码）。
//
// 与 emit 分开：emit 的契约是"真跑的结果"，而 dry-run 的契约是"计划"。
// 混用一个函数会让两者字段互相污染，测试也就分不清"计划"与"结果"。
func printPlan(fields skillResult, plan plannedAction) error {
	// dry-run 从不修改存储，因此即使命令原本会因为竞争而失败，
	// 这里也恒为 success:true；真正的结论在 status/planned 里。
	fields.Success = true
	fields.Status = planStatus
	fields.DryRun = true
	fields.Planned = &plan
	fields.Error = ""
	if outputFormat == "table" {
		return writeTable(os.Stdout, fields)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(fields)
}

// planStatus 是 dry-run 的唯一 status 词。
//
// 故意不用 "released"/"completed" 这些真跑词汇：Agent 见过一次
// status:"released" 之后就会把它当成"已经做完了"，而 dry-run 什么都没做。
const planStatus = "planned"

// dryRunEnabled 是各命令读同一个全局 --dry-run 的入口。
func dryRunEnabled() bool { return skillDryRun }

// 预演里复用的稳定动词。集中定义：脚本按这些字符串做审计统计，
// 散在各文件里手写会在某次改动里悄悄换掉一个词，让下游统计断档。
const (
	actionRelease  = "release"
	actionComplete = "complete"
	actionAbort    = "abort"
	actionAck      = "ack"
	actionPush     = "push"
	actionClaim    = "claim"
	actionAcquire  = "acquire"
	actionRenew    = "renew"
	actionWrite    = "write"
	actionDelete   = "delete"
	actionSweep    = "sweep"
	actionRun      = "run"
)
