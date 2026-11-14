// Package wstask 工作区任务说明文件（默认 TASK.md，按工作区可覆盖）的磁盘读取。
//
// 设计要点：每次调用都实时读磁盘，不做任何内存缓存——用户手改文件后
// 下一次读取立即生效（等效于按 mtime/size 恒失效）。20KB 读取上限
// 用于防止超大文件拖垮调度员上下文。
package wstask

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultFileName 任务说明文件默认名（workspaces.task_file 为空时使用）。
	DefaultFileName = "TASK.md"
	// MaxReadBytes read_workspace_task 全文读取上限（20KB），超出截断并标注。
	MaxReadBytes = 20 * 1024
	// SummaryRunes list_workspaces 摘要长度（要求 200~500 字，取 300）。
	SummaryRunes = 300
	// DigestRunes 系统提示「工作区台账」里每条任务说明摘要的长度。
	// 台账 short() 上限 90 字，摘要留出截断标注的空间。
	DigestRunes = 70
)

// FileName 解析任务说明文件名：空值（含历史行的 NULL 或空串）按默认 TASK.md 处理。
func FileName(configured string) string {
	name := strings.TrimSpace(configured)
	if name == "" {
		return DefaultFileName
	}
	return name
}

// ValidFileName 自定义任务说明文件名合法性：非空纯文件名，
// 禁止路径分隔符（/ 与 \）与 . / ..，防止越出工作区目录。
func ValidFileName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsRune(name, '\\') {
		return false
	}
	return name == filepath.Base(name)
}

// PathFor 工作区目录 + 配置文件名 → 任务说明文件完整路径。
func PathFor(workspaceDir, configured string) string {
	return filepath.Join(workspaceDir, FileName(configured))
}

// Read 每次实时读磁盘返回全文。exists=false 表示文件不存在（不是错误）。
func Read(workspaceDir, configured string) (content string, exists bool, err error) {
	b, err := os.ReadFile(PathFor(workspaceDir, configured))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return string(b), true, nil
}

// ReadBounded 读取任务说明全文并按 MaxReadBytes 截断。
// 返回展示文本、文件是否存在、是否发生截断；文件不存在时 exists=false 且不视为错误。
func ReadBounded(workspaceDir, configured string) (text string, exists bool, truncated bool, err error) {
	f, err := os.Open(PathFor(workspaceDir, configured))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, false, nil
		}
		return "", false, false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxReadBytes+1))
	if err != nil {
		return "", true, false, err
	}
	if len(b) > MaxReadBytes {
		b = trimPartialRune(b[:MaxReadBytes])
		truncated = true
	}
	text = string(b)
	if truncated {
		text += fmt.Sprintf("\n\n…（任务说明超过 %dKB 上限，已截断；完整内容请直接查看文件）",
			MaxReadBytes/1024)
	}
	return text, true, truncated, nil
}

// trimPartialRune 按字节截断后去掉尾部可能残留的不完整 UTF-8 序列。
func trimPartialRune(b []byte) []byte {
	for i := 0; i < 3 && len(b) > 0 && !utf8.Valid(b); i++ {
		b = b[:len(b)-1]
	}
	return b
}

// Summary 压缩空白后取前 maxRunes 字；超长时追加截断标注。
func Summary(content string, maxRunes int) string {
	text := strings.Join(strings.Fields(content), " ")
	r := []rune(text)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return text
	}
	return string(r[:maxRunes]) + fmt.Sprintf("…（已截断，全文 %d 字）", len(r))
}
