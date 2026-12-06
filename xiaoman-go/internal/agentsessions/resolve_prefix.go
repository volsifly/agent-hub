// resolve_prefix.go 会话 id 前缀解析：run_codex 等派发工具的 session_id 参数
// 可能只带了完整 thread/session uuid 的前缀（台账/通知里常见的 8 位短 id），
// 直接拿去 resume 会被 CLI 拒绝（codex app-server 报
// "invalid session id: invalid length: expected length 32"），随后静默回退新建
// 会话，造成"传了 session_id 却没延续上下文"。
//
// 这里把短前缀解析回唯一完整 id，数据源（按序）：
//  1. agent_sessions 复用表（本服务登记过的 active session）；
//  2. 本机会话存储（codex ~/.codex/sessions 下 rollout 文件名内嵌 thread uuid）。
//
// 规则：唯一命中 → 返回完整 id；多命中 → 返回歧义错误（宁可报错也不误接别的
// 会话）；无命中 → 返回空串，交由原流程（resume 失败时按显著告警兜底）。
package agentsessions

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"xiaoman/internal/db"
)

// codexSessionsRootOverride 测试注入用；非空时替代默认的 ~/.codex/sessions。
var codexSessionsRootOverride string

// LooksLikeCompleteSessionID 判断是否已是完整会话 id：ACP 系（ses_…）、
// 32 位 hex（uuid 去连字符）或更长的 id 都视为完整，无需前缀解析。
func LooksLikeCompleteSessionID(id string) bool {
	s := strings.TrimSpace(id)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "ses_") {
		return true
	}
	compact := strings.ReplaceAll(s, "-", "")
	if len(compact) < 32 {
		return false
	}
	for _, c := range compact {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

// ResolveSessionIDPrefix 把可能被截断的会话 id 解析为唯一完整 id。
// database 可为 nil（跳过复用表来源）。返回值：
//   - (完整 id, nil)：唯一命中（可能与入参相同，调用方无需区分）；
//   - ("", nil)：无命中，按原 id 继续原流程；
//   - ("", err)：歧义/参数非法，调用方应拒绝派发并提示传完整 id。
func ResolveSessionIDPrefix(database *db.DB, agent, rawID string) (string, error) {
	id := strings.TrimSpace(rawID)
	if id == "" {
		return "", nil
	}
	if LooksLikeCompleteSessionID(id) {
		return id, nil
	}
	query := strings.ReplaceAll(strings.ToLower(id), "-", "")
	if len(query) < 4 {
		return "", fmt.Errorf("前缀 %q 过短，无法安全解析（请传完整会话 id）", id)
	}
	// normalized → 完整 id（保持去重；多来源命中同一 id 时只留一份）
	seen := map[string]string{}
	if database != nil {
		ids, err := database.FindActiveSessionIDsByPrefix(agent, query)
		if err != nil {
			return "", err
		}
		for _, full := range ids {
			// 跳过截断脏数据：缺陷期曾把调用方误传的短前缀原样登记进复用表
			// （cli_session_id=8 位短 id 的行）。这类 id 永远无法被 CLI resume
			// （codex 要求 32 位 hex），参与前缀匹配只会与对应完整 id 形成
			// 假歧义，必须排除。
			if !LooksLikeCompleteSessionID(full) {
				continue
			}
			n := strings.ReplaceAll(strings.ToLower(full), "-", "")
			if strings.HasPrefix(n, query) {
				seen[n] = full
			}
		}
	}
	for _, full := range scanLocalSessionIDs(agent) {
		n := strings.ReplaceAll(strings.ToLower(full), "-", "")
		if strings.HasPrefix(n, query) {
			seen[n] = full
		}
	}
	switch len(seen) {
	case 0:
		return "", nil
	case 1:
		for _, full := range seen {
			return full, nil
		}
	}
	// 歧义：列出候选（按规范化 id 排序，保证信息稳定）
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	cands := make([]string, 0, len(keys))
	for _, k := range keys {
		cands = append(cands, seen[k])
	}
	return "", fmt.Errorf("前缀 %q 命中 %d 个会话（%s），歧义无法续接，请传完整会话 id",
		id, len(seen), strings.Join(cands, ", "))
}

// scanLocalSessionIDs 扫描本机会话存储中内嵌会话 id 的文件名（当前仅 codex：
// rollout-<时间戳>-<uuid>.jsonl）。只读文件名，不解析内容，开销可控。
func scanLocalSessionIDs(agent string) []string {
	if agent != "codex" {
		return nil
	}
	root := codexSessionsRootOverride
	if root == "" {
		home, err := osUserHomeDir()
		if err != nil {
			return nil
		}
		root = filepath.Join(home, ".codex", "sessions")
	}
	var ids []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		base := strings.TrimSuffix(strings.TrimPrefix(name, "rollout-"), ".jsonl")
		// 文件名形如 2026-11-17T14-21-37-01a1e82b-0c8a-7832-a088-6a702639e099，
		// 末尾 36 位是 thread uuid（连字符格式）。
		if len(base) < 36 {
			return nil
		}
		uuid := base[len(base)-36:]
		if isUUIDFormat(uuid) {
			ids = append(ids, uuid)
		}
		return nil
	})
	return ids
}

// isUUIDFormat 36 位连字符 uuid 形态校验（8-4-4-4-12，hex）。
func isUUIDFormat(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}
