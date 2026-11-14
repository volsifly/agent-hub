// approval.go app-server 审批请求处理：默认策略保守——只读/白名单命令自动放行，
// 其余拒绝并上报（写入任务日志，随完成事件回到台账/汇报链路）。策略可用环境变量调整：
//
//	AGENT_HUB_CODEX_APPROVAL=whitelist|allow_all|deny_all   （默认 whitelist）
//	AGENT_HUB_CODEX_APPROVAL_WHITELIST=make,cmake,...        （额外放行的命令前缀）
package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// Policy 审批策略。
type Policy struct {
	Mode      string   // whitelist | allow_all | deny_all
	Whitelist []string // 额外放行命令前缀（小写）
}

// 默认只读命令白名单：单命令词首（basename 后）匹配。
// 注意：不含可执行任意代码的解释器（node/python 等）与网络工具（curl 等）——
// 这些默认拒绝，可通过 AGENT_HUB_CODEX_APPROVAL_WHITELIST 显式放行。
var defaultReadOnlyCommands = map[string]bool{
	"ls": true, "pwd": true, "cat": true, "head": true, "tail": true, "less": true,
	"grep": true, "rg": true, "ag": true, "find": true, "fd": true, "locate": true,
	"file": true, "stat": true, "wc": true, "du": true, "df": true, "tree": true,
	"ps": true, "top": true, "free": true, "uptime": true, "whoami": true, "id": true,
	"env": true, "printenv": true, "date": true, "uname": true, "hostname": true,
	"which": true, "whereis": true, "type": true, "echo": true, "printf": true,
	"sort": true, "uniq": true, "cut": true, "diff": true,
	"comm": true, "jq": true, "column": true, "realpath": true, "basename": true,
	"dirname": true, "readlink": true, "sha256sum": true, "md5sum": true, "cksum": true,
	"git": true,
}

// 多词白名单前缀：版本查询 / 构建校验 / git 只读子命令等。
var defaultReadOnlyPrefixes = [][]string{
	{"git", "status"}, {"git", "log"}, {"git", "diff"}, {"git", "show"}, {"git", "branch"},
	{"git", "remote"}, {"git", "rev-parse"}, {"git", "ls-files"}, {"git", "ls-remote"},
	{"git", "blame"}, {"git", "shortlog"}, {"git", "describe"}, {"git", "cat-file"},
	{"git", "config", "--get"}, {"git", "config", "--list"},
	{"node", "--version"}, {"node", "-v"}, {"npm", "view"}, {"npm", "ls"}, {"npm", "list"},
	{"npm", "run"}, {"npm", "test"}, {"npx", "--version"},
	{"python3", "--version"}, {"python", "--version"}, {"pip", "list"}, {"pip3", "list"},
	{"go", "version"}, {"go", "build"}, {"go", "test"}, {"go", "vet"}, {"go", "doc"},
	{"go", "list"}, {"go", "fmt"}, {"cargo", "build"}, {"cargo", "test"}, {"cargo", "check"},
	{"java", "-version"}, {"uv", "--version"}, {"docker", "ps"}, {"docker", "images"},
	{"kubectl", "get"}, {"systemctl", "status"}, {"journalctl"},
}

func normalizeCommand(command string) []string {
	fields := strings.Fields(strings.ToLower(command))
	out := make([]string, 0, len(fields))
	for i, f := range fields {
		if i == 0 {
			// 处理 /usr/bin/ls、env LS=1 ls 等形态
			f = path.Base(f)
			if f == "sudo" || f == "env" || f == "nohup" || f == "command" || f == "time" {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// DecideCommand 判断一条 shell 命令是否自动放行。返回 (allow, 原因)。
func (p *Policy) DecideCommand(command string) (bool, string) {
	switch p.Mode {
	case "allow_all":
		return true, "审批策略 allow_all"
	case "deny_all":
		return false, "审批策略 deny_all"
	}
	words := normalizeCommand(command)
	if len(words) == 0 {
		return false, "空命令"
	}
	extra := map[string]bool{}
	for _, w := range p.Whitelist {
		extra[strings.ToLower(strings.TrimSpace(w))] = true
	}
	if defaultReadOnlyCommands[words[0]] || extra[words[0]] {
		// 单词白名单里的多词命令（go/npm/cargo 等）需命中只读子命令前缀；
		// 普通只读命令（ls/cat/grep...）直接放行
		if isMultiWordTool(words[0]) {
			if matchPrefix(words, extra) {
				return true, "命中只读白名单前缀"
			}
			return false, denyReason(command)
		}
		// git 等需要检查子命令
		if words[0] == "git" {
			if matchPrefix(words, extra) {
				return true, "命中只读白名单前缀"
			}
			return false, denyReason(command)
		}
		return true, "命中只读白名单"
	}
	if matchPrefix(words, extra) {
		return true, "命中只读白名单前缀"
	}
	return false, denyReason(command)
}

func isMultiWordTool(name string) bool {
	switch name {
	case "go", "npm", "cargo", "uv", "kubectl":
		return true
	}
	return false
}

func matchPrefix(words []string, extra map[string]bool) bool {
	for n := len(words); n > 0; n-- {
		for _, pre := range defaultReadOnlyPrefixes {
			if len(pre) <= n && equalPrefix(words[:n], pre) {
				return true
			}
		}
	}
	// 额外白名单：按前 n 词匹配
	for n := 1; n <= len(words); n++ {
		key := strings.Join(words[:n], " ")
		if extra[key] {
			return true
		}
	}
	return false
}

func equalPrefix(a, b []string) bool {
	for i := range b {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func denyReason(command string) string {
	return fmt.Sprintf("命令 %q 超出只读/白名单审批策略，已按保守策略拒绝并上报", truncateForLog(command, 160))
}

func truncateForLog(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

// HandleServerRequest 实现 ServerHandler：处理 app-server 的各类 server → client 请求。
// 从本次请求参数解析 thread 标识并绑定到 note 闭包：审批日志据此定向写到对应 run，
// 并发多 run 时不会串到别的 run（修复 D）。
func (m *Manager) HandleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, error) {
	threadID, _ := idsFromParams(params)
	note := func(command string, allow bool, why string) {
		m.noteApproval(command, allow, why, threadID)
	}
	switch method {
	case "execCommandApproval":
		var p struct {
			Command []string `json:"command"`
			Cwd     string   `json:"cwd"`
			Reason  *string  `json:"reason"`
		}
		_ = json.Unmarshal(params, &p)
		cmd := strings.Join(p.Command, " ")
		allow, why := m.policy.DecideCommand(cmd)
		note(cmd, allow, why)
		if allow {
			return map[string]any{"decision": "approved"}, nil
		}
		return map[string]any{"decision": map[string]any{
			"denied": map[string]any{"rejection": why}}}, nil

	case "applyPatchApproval":
		var p struct {
			CallID      string         `json:"callId"`
			FileChanges map[string]any `json:"fileChanges"`
			Reason      *string        `json:"reason"`
		}
		_ = json.Unmarshal(params, &p)
		allow := m.policy.Mode == "allow_all"
		note("apply-patch "+formatChanges(p.FileChanges), allow,
			map[bool]string{true: "审批策略 allow_all", false: "补丁写入超出只读/白名单审批策略"}[allow])
		if allow {
			return map[string]any{"decision": "approved"}, nil
		}
		return map[string]any{"decision": map[string]any{
			"denied": map[string]any{"rejection": "补丁写入被审批策略拒绝，请在任务说明中申请写入权限或调整 AGENT_HUB_CODEX_APPROVAL"}}}, nil

	case "item/commandExecution/requestApproval":
		var p struct {
			Command *string `json:"command"`
			Kind    string  `json:"kind"`
		}
		_ = json.Unmarshal(params, &p)
		cmd := ""
		if p.Command != nil {
			cmd = *p.Command
		}
		allow, why := m.policy.DecideCommand(cmd)
		note(cmd, allow, why)
		if allow {
			return map[string]any{"decision": "accept"}, nil
		}
		return map[string]any{"decision": "decline"}, nil

	case "item/fileChange/requestApproval":
		allow := m.policy.Mode == "allow_all"
		note("file-change", allow,
			map[bool]string{true: "审批策略 allow_all", false: "文件写入超出只读/白名单审批策略"}[allow])
		if allow {
			return map[string]any{"decision": "accept"}, nil
		}
		return map[string]any{"decision": "decline"}, nil

	case "item/permissions/requestApproval":
		// 保守：不授予任何附加权限
		note("permissions-request", false, "权限提升请求被保守策略拒绝")
		return map[string]any{"permissions": map[string]any{"fileSystem": nil, "network": nil}, "scope": "turn"}, nil

	case "item/tool/requestUserInput":
		// 无人值守场景没有真人应答：返回空 answers
		note("tool-user-input", false, "无人值守，自动返回空答案")
		return map[string]any{"answers": map[string]any{}}, nil

	case "item/tool/call":
		// 动态工具调用：默认拒绝（成功=false）
		note("dynamic-tool-call", false, "动态工具调用未被授权")
		return map[string]any{"contentItems": []any{}, "success": false}, nil

	case "mcpServer/elicitation/request":
		note("mcp-elicitation", false, "MCP elicitation 被保守策略拒绝")
		return map[string]any{"action": "decline"}, nil

	default:
		return nil, fmt.Errorf("不支持的 server 请求: %s", method)
	}
}

func formatChanges(changes map[string]any) string {
	if len(changes) == 0 {
		return "(无文件)"
	}
	names := make([]string, 0, len(changes))
	for k := range changes {
		names = append(names, k)
	}
	return strings.Join(names, ",")
}

// noteApproval 记录一次审批决策（上报到任务日志与最近审批环形记录）。
// threadID 来自本次 server 请求参数（绑定到具体请求上下文），用于定向写对应 run
// 的日志；多 run 并发且无标识时不猜，避免日志串到别的 run。
func (m *Manager) noteApproval(command string, allow bool, why string, threadID string) {
	verb := map[bool]string{true: "放行", false: "拒绝"}[allow]
	entry := fmt.Sprintf("[%s] %s → %s", verb,
		truncateForLog(strings.TrimSpace(command), 200), why)
	m.approvalsMu.Lock()
	m.recentApprovals = append(m.recentApprovals, entry)
	if len(m.recentApprovals) > 50 {
		m.recentApprovals = m.recentApprovals[len(m.recentApprovals)-50:]
	}
	m.approvalsMu.Unlock()
	if runLog := m.approvalLogWriter(threadID); runLog != nil {
		fmt.Fprintf(runLog, "[审批%s] %s\n", verb, entry)
	}
}
