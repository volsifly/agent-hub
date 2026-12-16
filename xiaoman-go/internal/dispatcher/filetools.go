// filetools.go 受限的通用本地文件工具（file_read / file_write / file_append / list_dir）。
//
// 能力边界：
//   - 仅接受绝对路径；target 必须落在 config.FileToolRoots 白名单根目录内
//     （默认含 ObsidianNote vault、hub 自身 data 目录和 phone-archive，可由 AGENT_HUB_FILE_TOOL_ROOTS 追加）。
//   - 系统关键路径（/etc、/proc、/sys、/dev、/root、/usr 等）与越界路径一律拒绝。
//   - 解析符号链接后再次校验，防止经软链逃逸出白名单。
//   - 写操作限单次大小（默认 512KB，AGENT_HUB_FILE_TOOL_MAX_WRITE_KB 可配），读操作限 512KB。
//   - 拒绝读写 .sync-conflict-*（Obsidian 同步冲突副本），list_dir 跳过它们。
//
// 这些工具只升级调度员能力，不携带任何用户笔记内容，也不触碰 .git / obsidian-git 自动提交流程。
package dispatcher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// syncConflictRe 匹配 Obsidian 同步冲突副本文件名（如 .sync-conflict-xxx.md）。
var syncConflictRe = regexp.MustCompile(`^\.sync-conflict-`)

// systemCriticalRoots 一律拒绝访问的系统关键路径前缀（不含 "/" 本身，单独判定）。
var systemCriticalRoots = []string{
	"/etc", "/proc", "/sys", "/dev", "/boot", "/root",
	"/usr", "/bin", "/sbin", "/var", "/lib", "/lib64",
}

// isSystemCritical 判断绝对路径是否落在系统关键路径内（含其子树）。
func isSystemCritical(abs string) bool {
	clean := filepath.Clean(abs)
	if clean == string(os.PathSeparator) {
		return true
	}
	for _, root := range systemCriticalRoots {
		if clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// evalExistingPath 解析路径上已存在部分（含全部父目录）的符号链接，返回不含软链的绝对路径。
// 文件/目录本身不存在时只解析其祖先目录，便于对"待创建文件"做越界校验。
func evalExistingPath(p string) string {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return filepath.Clean(real)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
	return filepath.Clean(p)
}

// resolveFileTarget 校验并返回安全的绝对路径（已解析软链）。失败时返回人类可读原因。
func (d *Dispatcher) resolveFileTarget(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("未提供文件路径")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("仅接受绝对路径，收到：%s", raw)
	}
	abs := filepath.Clean(raw)
	if isSystemCritical(abs) {
		return "", fmt.Errorf("拒绝访问系统关键路径：%s", abs)
	}
	resolved := evalExistingPath(abs)
	if isSystemCritical(resolved) {
		return "", fmt.Errorf("软链指向系统关键路径，已拒绝：%s", resolved)
	}
	// 至少命中一个白名单根目录，且路径不在其父级/兄弟级（防 ../ 逃逸）。
	for _, root := range d.cfg.FileToolRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		absRoot, err := filepath.Abs(root)
		if err != nil || isSystemCritical(absRoot) {
			continue // 配置成系统关键路径的根目录直接忽略（护栏）
		}
		absRoot = filepath.Clean(absRoot)
		rel, err := filepath.Rel(absRoot, resolved)
		if err != nil {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		return resolved, nil
	}
	return "", fmt.Errorf("路径不在允许的白名单根目录内：%s（允许：%s）",
		abs, strings.Join(d.cfg.FileToolRoots, "、"))
}

// checkWriteSize 限制单次写入字节数，避免误写超大内容。
func (d *Dispatcher) checkWriteSize(content string) error {
	max := d.cfg.FileToolMaxWriteKB
	if max <= 0 {
		max = 512
	}
	if len(content) > max*1024 {
		return fmt.Errorf("写入内容 %d 字节，超过单次上限 %dKB；请分批写入或调大 AGENT_HUB_FILE_TOOL_MAX_WRITE_KB",
			len(content), max)
	}
	return nil
}

// ---------- 工具入参 ----------

type filePathArgs struct {
	Path string `json:"path" jsonschema:"目标文件的绝对路径，必须在允许的白名单根目录内"`
}

type fileWriteArgs struct {
	Path    string `json:"path" jsonschema:"目标文件的绝对路径，必须在允许的白名单根目录内"`
	Content string `json:"content" jsonschema:"要写入的完整内容（整体覆写该文件）"`
}

type fileAppendArgs struct {
	Path    string `json:"path" jsonschema:"目标文件的绝对路径，必须在允许的白名单根目录内"`
	Content string `json:"content" jsonschema:"要追加到文件末尾的内容；文件不存在时创建"`
}

type listDirArgs struct {
	Path string `json:"path" jsonschema:"要列出的目录绝对路径，必须在允许的白名单根目录内"`
}

// ---------- 工具实现（返回人类可读字符串，错误内嵌，与现有 Go 工具一致） ----------

func (d *Dispatcher) fileRead(_ context.Context, args filePathArgs) (string, error) {
	p, err := d.resolveFileTarget(args.Path)
	if err != nil {
		return "file_read 失败：" + err.Error(), nil
	}
	if syncConflictRe.MatchString(filepath.Base(p)) {
		return "file_read 失败：拒绝读取 Obsidian 同步冲突副本 .sync-conflict-*（请读主文件）", nil
	}
	st, err := os.Stat(p)
	if err != nil {
		return "file_read 失败：" + err.Error(), nil
	}
	if st.IsDir() {
		return "file_read 失败：目标是目录，请用 list_dir：" + p, nil
	}
	const readCap = 512 * 1024
	if st.Size() > readCap {
		return fmt.Sprintf("file_read 失败：文件 %d 字节，超过单次读取上限 %d 字节；请分段处理", st.Size(), readCap), nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "file_read 失败：" + err.Error(), nil
	}
	return fmt.Sprintf("已读取 %s（%d 字节）：\n%s", p, len(b), string(b)), nil
}

func (d *Dispatcher) fileWrite(_ context.Context, args fileWriteArgs) (string, error) {
	p, err := d.resolveFileTarget(args.Path)
	if err != nil {
		return "file_write 失败：" + err.Error(), nil
	}
	if syncConflictRe.MatchString(filepath.Base(p)) {
		return "file_write 失败：拒绝写入 .sync-conflict-*（Obsidian 同步冲突副本）", nil
	}
	if err := d.checkWriteSize(args.Content); err != nil {
		return "file_write 失败：" + err.Error(), nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "file_write 失败：创建父目录失败：" + err.Error(), nil
	}
	if err := os.WriteFile(p, []byte(args.Content), 0o644); err != nil {
		return "file_write 失败：" + err.Error(), nil
	}
	return fmt.Sprintf("已写入 %s（%d 字节，整体覆写）", p, len(args.Content)), nil
}

func (d *Dispatcher) fileAppend(_ context.Context, args fileAppendArgs) (string, error) {
	p, err := d.resolveFileTarget(args.Path)
	if err != nil {
		return "file_append 失败：" + err.Error(), nil
	}
	if syncConflictRe.MatchString(filepath.Base(p)) {
		return "file_append 失败：拒绝写入 .sync-conflict-*（Obsidian 同步冲突副本）", nil
	}
	if err := d.checkWriteSize(args.Content); err != nil {
		return "file_append 失败：" + err.Error(), nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "file_append 失败：创建父目录失败：" + err.Error(), nil
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "file_append 失败：" + err.Error(), nil
	}
	n, writeErr := f.WriteString(args.Content)
	closeErr := f.Close()
	if writeErr != nil {
		return "file_append 失败：" + writeErr.Error(), nil
	}
	if closeErr != nil {
		return "file_append 失败：关闭文件失败：" + closeErr.Error(), nil
	}
	return fmt.Sprintf("已追加 %d 字节到 %s", n, p), nil
}

func (d *Dispatcher) listDir(_ context.Context, args listDirArgs) (string, error) {
	p, err := d.resolveFileTarget(args.Path)
	if err != nil {
		return "list_dir 失败：" + err.Error(), nil
	}
	st, err := os.Stat(p)
	if err != nil {
		return "list_dir 失败：" + err.Error(), nil
	}
	if !st.IsDir() {
		return "list_dir 失败：目标不是目录：" + p, nil
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return "list_dir 失败：" + err.Error(), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "目录 %s：\n", p)
	shown := 0
	for _, e := range entries {
		name := e.Name()
		if syncConflictRe.MatchString(name) {
			continue // 跳过同步冲突副本，避免把它当成笔记正文
		}
		typ := "FILE"
		if e.IsDir() {
			typ = "DIR "
		}
		size := int64(0)
		if info, infoErr := e.Info(); infoErr == nil && info != nil {
			size = info.Size()
		}
		fmt.Fprintf(&b, "  [%s] %10d  %s\n", typ, size, name)
		shown++
	}
	fmt.Fprintf(&b, "（共 %d 项，已跳过 .sync-conflict-*）", shown)
	return b.String(), nil
}
