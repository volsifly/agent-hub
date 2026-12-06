// Package piext pi agent 侧「主动上报」扩展的安装器。
//
// pi（@earendil-works/pi-coding-agent）支持全局扩展目录自动发现
// （~/.pi/agent/extensions/，print 与交互模式都加载）。本包把内嵌的
// xiaoman-report.ts 扩展同步到该目录：扩展在 pi 会话退出（session_shutdown
// reason=quit）时把任务结果主动 POST 回小满 /api/events（agent_completed、
// channel=agent_hook），并写入结果侧车文件供 hook-runner 兜底对账。
//
// 设计背景（2026-11-19 架构返工）：小满派发任务的完成回报以「agent 侧主动
// POST」为准；pi 的模型失败不返回非零退出码，调度侧读退出码会误记 done，
// 因此 pi 的完成事件必须由 pi 进程内的扩展按真实结果上报。
package piext

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
)

//go:embed xiaoman-report.ts
var extensionTS string

const extensionFile = "xiaoman-report.ts"

// InstallDir 返回 pi 全局扩展目录（~/.pi/agent/extensions）。
func InstallDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".pi", "agent", "extensions"), nil
}

// EnsureInstalled 把内嵌扩展同步到 pi 全局扩展目录（内容一致则跳过写入）。
// 失败只影响「agent 自回报」能力（runner 会回退代发），调用方按需记日志。
func EnsureInstalled() error {
	dir, err := InstallDir()
	if err != nil {
		return err
	}
	return InstallTo(dir)
}

// InstallTo 把扩展写入指定目录（幂等：内容相同不重写；先写临时文件再改名，
// 避免 pi 正在加载时读到半截文件）。内容有变化时清除 jiti 的 TS 转换缓存：
// pi 用 jiti 加载扩展（缓存落在 $TMPDIR/jiti/<名称>.<路径哈希>.mjs），缓存键
// 不含源文件内容/时间戳，源文件更新后旧缓存仍会被命中——2026-11-19 至 11-22
// 的扩展改动（含重试加深）因此从未真正生效（run#418 实测复现）。缓存文件名
// 前缀取扩展文件名（xiaoman-report），按前缀清理即可覆盖全局/项目两种加载路径。
func InstallTo(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(dir, extensionFile)
	if b, err := os.ReadFile(dst); err == nil && string(b) == extensionTS {
		return nil
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, []byte(extensionTS), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	bustJitiCache()
	return nil
}

// bustJitiCache 清理 jiti 对本扩展的陈旧转换缓存（内容变更后才调用）。
// 失败只影响「更新是否立即生效」，不影响安装本身，错误静默（记 stderr 由调用方日志兜底）。
func bustJitiCache() {
	jitiDir := filepath.Join(os.TempDir(), "jiti")
	entries, err := os.ReadDir(jitiDir)
	if err != nil {
		return
	}
	const prefix = "xiaoman-report"
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		_ = os.Remove(filepath.Join(jitiDir, e.Name()))
	}
}
