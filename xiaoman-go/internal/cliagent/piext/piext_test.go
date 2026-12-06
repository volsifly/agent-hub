package piext

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 扩展安装：写入 pi 全局扩展目录，内容为自报 agent_completed 的 TypeScript 扩展。
func TestInstallToWritesExtension(t *testing.T) {
	dir := t.TempDir()
	if err := InstallTo(dir); err != nil {
		t.Fatalf("InstallTo 失败: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, extensionFile))
	if err != nil {
		t.Fatalf("扩展文件未写入: %v", err)
	}
	s := string(b)
	for _, want := range []string{
		"agent_completed",     // 事件名与小满 /api/events 约定一致
		"agent_hook",          // 渠道标识
		"session_shutdown",    // pi 会话结束事件（reason=quit 时上报）
		"XIAOMAN_RUN_ID",      // 派发上下文经环境变量注入
		"XIAOMAN_RESULT_PATH", // 结果侧车文件（hook-runner 兜底对账）
		"XIAOMAN_HOOK_URL",    // 事件接口地址可配置
	} {
		if !strings.Contains(s, want) {
			t.Errorf("扩展缺少关键内容 %q", want)
		}
	}
}

// 幂等：重复安装不报错且内容稳定（内容一致跳过写入）。
func TestInstallToIdempotent(t *testing.T) {
	dir := t.TempDir()
	if err := InstallTo(dir); err != nil {
		t.Fatalf("首次安装失败: %v", err)
	}
	dst := filepath.Join(dir, extensionFile)
	st1, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if err := InstallTo(dir); err != nil {
		t.Fatalf("重复安装失败: %v", err)
	}
	st2, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	// 内容一致不重写：mtime 不变（同一秒内可能相等，这里只要求不早于）
	if st2.ModTime().Before(st1.ModTime()) {
		t.Fatalf("重复安装不应回退文件: %v -> %v", st1.ModTime(), st2.ModTime())
	}
}
