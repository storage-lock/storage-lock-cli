package cmd

// 版本信息。默认值用于 `go build` / `go install` 的场景；
// 正式发布时由 goreleaser 通过 -ldflags 覆盖（见 .goreleaser.yaml）。

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// 以下三个变量由 goreleaser 注入，不要在业务代码里读它们——
// 用 VersionString() 以便将来换实现（例如读 build info）。
var (
	version   = ""
	commit    = ""
	buildDate = ""
)

// resolvedVersion 返回可信的版本串。
//
// 优先级：
//  1. goreleaser 注入的 version（发行产物）；
//  2. 构建信息里的模块版本——`go install ...@v0.2.4` 会写进 vcs/buildinfo，
//     用户装完能自查版本，而不是看到一个无意义的 "dev"；
//  3. 最后才是 "dev"（本地 `go build` 的预期结果）。
func resolvedVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

// resolvedCommit / resolvedDate 同理：goreleaser 注入优先，其次 buildinfo 的 vcs.revision。
func resolvedCommit() string {
	if commit != "" {
		return commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		short := ""
		for _, st := range bi.Settings {
			switch st.Key {
			case "vcs.revision":
				if len(st.Value) >= 7 {
					short = st.Value[:7]
				} else {
					short = st.Value
				}
			case "vcs.time":
				if buildDate == "" {
					buildDate = st.Value
				}
			}
		}
		if short != "" {
			return short
		}
	}
	return "none"
}

func resolvedDate() string {
	if buildDate != "" {
		return buildDate
	}
	return "unknown"
}

func init() {
	rootCmd.AddCommand(versionCmd)
	// 让 `--version` 与 `version` 子命令行为一致：Agent 和脚本两处都会用到。
	rootCmd.Version = VersionString()
	rootCmd.SetVersionTemplate("{{.Version}}\n")
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "print version, commit and build date",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		if outputFormat == "table" || !jsonPassthrough() {
			fmt.Fprintf(os.Stdout, "storage-lock-cli %s (commit %s, built %s, %s/%s, go %s)\n",
				resolvedVersion(), resolvedCommit(), resolvedDate(),
				runtime.GOOS, runtime.GOARCH, runtime.Version())
			return
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{
			"name":       "storage-lock-cli",
			"version":    resolvedVersion(),
			"commit":     resolvedCommit(),
			"build_date": resolvedDate(),
			"os":         runtime.GOOS,
			"arch":       runtime.GOARCH,
			"go_version": runtime.Version(),
		})
	},
}

// VersionString 返回适合 `--version` 的单行输出。
func VersionString() string { return resolvedVersion() }

// jsonPassthrough 判断当前输出是否应为 JSON。
//
// `version` 是给人看还是给 Agent 看，取决于全局 --output；
// 默认（json）时输出结构化结果，便于脚本解析。
func jsonPassthrough() bool { return outputFormat == "json" }
