// Package agentprofiles 定时摸底各 CLI agent（对应 app/agent_profiles.py +
// app/profile_sessions.py）：版本、MCP、Skills、Session、额度线索 + 历史 session 同步。
//
//   - 只读探测命令 + 短超时，失败可容忍（记录"不可用"而非报错）
//   - 结果写入 data/agent_profiles.md，调度员通过 read_agent_profiles 工具查阅
//   - 频率 AGENT_PROFILE_SURVEY_HOURS 控制：默认 24（按天）
//   - 摸底后顺带把本机历史 session 以 source='profile_scan' 幂等同步进 agent_sessions
package agentprofiles

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"xiaoman/internal/agentsessions"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// 每个 agent 的只读探测命令（名称, argv）；命令不存在/超时则记为不可用
var surveyCommands = map[string][][2]string{
	"codex":     {{"版本", "codex --version"}, {"MCP 服务", "codex mcp list"}, {"登录与额度", "codex login status"}},
	"claude":    {{"版本", "claude --version"}, {"MCP 服务", "claude mcp list"}},
	"codebuddy": {{"版本", "codebuddy --version"}, {"MCP 服务", "codebuddy mcp list"}},
	// opcnode = OpenCode（经 ACP 接入）；models 列表截断由 runCmd 的 2000 字上限负责
	"opcnode": {{"版本", "opencode --version"}, {"可用模型", "opencode models"}},
	// omp = OMP（经 ACP 接入；默认模型见 acp.OmpDefaultModel，当前 deepseek/deepseek-flash，不占 GLM 套餐）
	"omp": {{"版本", "omp --version"}, {"可用模型", "omp models"}},
	// pi = pi coding agent（直接命令行接入，默认 GLM Coding Plan 的 glm-5.3-flash）
	"pi": {{"版本", "pi --version"}},
	// antigravity = Google Antigravity CLI（agy，经 ACP 接入；默认模型跟随 agy 本机
	// settings.json，当前 Gemini 4 Neon (Low)，额度走 Google/Gemini 账号）
	"antigravity": {{"版本", "agy --version"}, {"可用模型", "agy models"}},
}

// 会话存储目录（用于估算历史 session 数量）与 Skills 目录
var sessionDirs = map[string]string{
	"codex": "~/.codex/sessions", "claude": "~/.claude/projects",
	"codebuddy":   "~/.codebuddy/projects",
	"opcnode":     "~/.local/share/opencode/storage/session",
	"pi":          "~/.pi/agent/sessions",
	"antigravity": "~/.gemini/antigravity-cli/conversations",
}
var skillsDirs = map[string]string{
	"claude": "~/.claude/skills", "codebuddy": "~/.codebuddy/skills",
	"codex": "~/.codex/skills", "opcnode": "~/.config/opencode/skills",
}

// MaxSessionsPerAgent 单个 CLI 最多登记的历史 session 数（防止全量扫描拖慢启动）。
const MaxSessionsPerAgent = 200

func logf(format string, args ...any) {
	log.Printf("[agent-profiles] "+format, args...)
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/"))
		}
	}
	return p
}

// ProfileFile 摸底报告路径。
func ProfileFile(cfg *config.Config) string {
	return filepath.Join(cfg.DataDir, "agent_profiles.md")
}

func splitCmd(cmd string) []string { return strings.Fields(cmd) }

// runCmd 跑一条只读探测命令，返回输出；失败/超时返回不可用说明。
func runCmd(cmd string, timeout time.Duration) string {
	parts := splitCmd(cmd)
	if len(parts) == 0 {
		return "（命令不存在）"
	}
	c := exec.Command(parts[0], parts[1:]...)
	c.Stdin = nil
	out := &strings.Builder{}
	c.Stdout = out
	c.Stderr = out
	if err := c.Start(); err != nil {
		return "（命令不存在）"
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		_ = c.Process.Kill()
		<-done
		return "（探测超时）"
	}
	text := strings.TrimSpace(out.String())
	r := []rune(text)
	if len(r) > 2000 {
		text = string(r[:2000])
	}
	if text == "" {
		return "（无输出）"
	}
	return text
}

// dirSummary 目录概览：条目数量 + 前 maxItems 个名字。
func dirSummary(pathStr string, maxItems int) string {
	p := expandHome(pathStr)
	entries, err := os.ReadDir(p)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Sprintf("（目录不存在: %s）", pathStr)
		}
		return fmt.Sprintf("（读取失败: %v）", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "（空）"
	}
	head := strings.Join(names[:min(maxItems, len(names))], "、")
	more := ""
	if len(names) > maxItems {
		more = fmt.Sprintf(" …等共 %d 项", len(names))
	}
	return fmt.Sprintf("共 %d 项：%s%s", len(names), head, more)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func surveyAgent(cfg *config.Config, name string) string {
	var lines []string
	lines = append(lines, "## "+name, "")
	for _, pair := range surveyCommands[name] {
		label, cmd := pair[0], pair[1]
		out := runCmd(cmd, 25*time.Second)
		lines = append(lines, "### "+label, "```\n"+out+"\n```", "")
	}
	lines = append(lines, "### Skills（本机目录）")
	lines = append(lines, dirSummary(skillsDirs[name], 8), "")
	lines = append(lines, "### Sessions（本机目录概览）")
	lines = append(lines, dirSummary(sessionDirs[name], 8), "")
	return strings.Join(lines, "\n")
}

// RunSurvey 采集全部 agent 摸底报告，写入 data/agent_profiles.md 并返回内容。
func RunSurvey(cfg *config.Config, database *db.DB) string {
	started := time.Now()
	var sections []string
	names := make([]string, 0, len(surveyCommands))
	for n := range surveyCommands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		if !cfg.AgentEnabled(name) {
			continue
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					sections = append(sections, fmt.Sprintf("## %s\n\n（摸底失败: %v）", name, r))
				}
			}()
			sections = append(sections, surveyAgent(cfg, name))
		}()
	}
	doc := fmt.Sprintf("# CLI Agent 摸底报告\n\n- 采集时间：%s\n"+
		"- 采集方式：只读命令与目录概览，定额线索以官方控制台为准\n\n%s",
		db.Now(), strings.Join(sections, "\n---\n\n"))
	path := ProfileFile(cfg)
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		logf("摸底报告写入失败: %v", err)
		return doc
	}
	logf("摸底完成，耗时 %.1fs → %s", time.Since(started).Seconds(), path)
	// 摸底后顺带把历史 session 幂等同步进 agent_sessions（失败不影响摸底结果）
	stats := SyncProfileSessions(cfg, database)
	_ = stats
	return doc
}

// ReadProfiles 读取当前摸底报告（供调度员工具调用）。
func ReadProfiles(cfg *config.Config) string {
	b, err := os.ReadFile(ProfileFile(cfg))
	if err != nil {
		return "（摸底报告尚未生成，稍后再试；报告按定时任务自动更新）"
	}
	return string(b)
}

// SurveyLoop 后台循环：启动即采集一次，之后按 AGENT_PROFILE_SURVEY_HOURS 间隔执行。
func SurveyLoop(cfg *config.Config, database *db.DB, done <-chan struct{}) {
	interval := time.Duration(maxFloat64(0.5, cfg.AgentProfileSurveyHours) * float64(time.Hour))
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logf("摸底异常（不影响服务）: %v", r)
				}
			}()
			RunSurvey(cfg, database)
		}()
		select {
		case <-done:
			return
		case <-time.After(interval):
		}
	}
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// ---------- 历史 session 同步（对应 profile_sessions.py） ----------

func ts(mtime time.Time) string { return mtime.Format("2006-01-02T15:04:05") }

// dirToProjectPath Claude Code 项目目录名（-home-volsifly-work-x）反解为路径。
func dirToProjectPath(dirName string) string {
	if !strings.HasPrefix(dirName, "-") {
		dirName = "-" + dirName
	}
	return strings.ReplaceAll(dirName, "-", "/")
}

// peekJSONL 一次扫描返回 (首条真实用户消息文本, cwd)；跳过系统注入文本。
func peekJSONL(path string, limitLines int) (string, string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	textFound, cwd := "", ""
	for i, line := range strings.Split(string(b), "\n") {
		if i >= limitLines && textFound != "" && cwd != "" {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			continue
		}
		if cwd == "" {
			if s, ok := obj["cwd"].(string); ok {
				cwd = s
			}
		}
		text := ""
		// claude 格式：{"type":"user","message":{"role":"user","content":...}}
		if t, _ := obj["type"].(string); t == "user" {
			if msg, ok := obj["message"].(map[string]any); ok {
				switch c := msg["content"].(type) {
				case string:
					text = strings.TrimSpace(c)
				case []any:
					for _, part := range c {
						if pm, ok := part.(map[string]any); ok {
							if pt, _ := pm["type"].(string); pt == "text" {
								if s, _ := pm["text"].(string); s != "" {
									text = strings.TrimSpace(s)
									break
								}
							}
						}
					}
				}
			}
		}
		// codex 格式：{"type":"response_item","payload":{"role":"user",...}}
		if payload, ok := obj["payload"].(map[string]any); ok {
			if role, _ := payload["role"].(string); role == "user" {
				if content, ok := payload["content"].([]any); ok {
					for _, part := range content {
						if pm, ok := part.(map[string]any); ok {
							if s, _ := pm["text"].(string); s != "" && text == "" {
								text = strings.TrimSpace(s)
							}
						}
					}
				}
			}
		}
		// 过滤系统注入（<task>/<环境提示>/# 开头的说明文本），取真实需求
		if text != "" && !strings.HasPrefix(text, "<") && !strings.HasPrefix(text, "#") &&
			!strings.HasPrefix(text, "Caveat:") && !strings.HasPrefix(text, "This session") {
			r := []rune(text)
			if len(r) > 200 {
				r = r[:200]
			}
			if textFound == "" {
				textFound = string(r)
			}
		}
		if textFound != "" && cwd != "" {
			break
		}
	}
	return textFound, cwd
}

func isUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	hex := "0123456789abcdefABCDEF"
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !strings.ContainsRune(hex, c) {
			return false
		}
	}
	return true
}

func scanClaude() []map[string]string {
	root := expandHome("~/.claude/projects")
	var items []map[string]string
	projDirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, pd := range projDirs {
		if !pd.IsDir() {
			continue
		}
		projPath := filepath.Join(root, pd.Name())
		projectPath := ""
		indexed := map[string]map[string]any{}
		indexPath := filepath.Join(projPath, "sessions-index.json")
		if b, err := os.ReadFile(indexPath); err == nil {
			var data map[string]any
			if json.Unmarshal(b, &data) == nil {
				if entries, ok := data["entries"].([]any); ok {
					for _, e := range entries {
						em, ok := e.(map[string]any)
						if !ok {
							continue
						}
						sid, _ := em["sessionId"].(string)
						if sid != "" {
							indexed[sid] = em
							if projectPath == "" {
								if p, _ := em["projectPath"].(string); p != "" {
									projectPath = p
								}
							}
						}
					}
				}
			}
		}
		if projectPath == "" {
			projectPath = dirToProjectPath(pd.Name())
		}
		files, _ := filepath.Glob(filepath.Join(projPath, "*.jsonl"))
		for _, f := range files {
			sid := strings.TrimSuffix(filepath.Base(f), ".jsonl")
			if !isUUID(sid) {
				continue // 非 session 文件（如 memory 之外的杂项）
			}
			entry := indexed[sid]
			firstText, jsonlCwd := peekJSONL(f, 50)
			lastUsed := ""
			if entry != nil {
				if mt, ok := entry["fileMtime"].(float64); ok && mt > 0 {
					lastUsed = ts(time.Unix(int64(mt/1000), 0))
				}
			}
			if lastUsed == "" {
				if st, err := os.Stat(f); err == nil {
					lastUsed = ts(st.ModTime())
				}
			}
			firstPrompt := ""
			if entry != nil {
				firstPrompt, _ = entry["firstPrompt"].(string)
			}
			proj := firstPrompt
			if proj == "" {
				proj = firstText
			}
			path := projectPath
			if jsonlCwd != "" {
				path = jsonlCwd
			}
			if entry != nil {
				if p, _ := entry["projectPath"].(string); p != "" {
					path = p
				}
			}
			items = append(items, map[string]string{
				"agent": "claude", "cli_session_id": sid,
				// 路径优先级：索引 projectPath > jsonl 内 cwd > 目录名反解（最不可靠）
				"project_path": agentsessions.NormalizePath(path),
				"topic":        agentsessions.NormalizeTopic(proj),
				"last_used_at": lastUsed,
			})
		}
	}
	return items
}

// codexMetaScanMaxLines 元数据逐行扫描的行数上限：rollout 正常首行即
// session_meta，第一行就能返回；仅当首行缺失/损坏时才继续向后找，
// 设上限避免在无元数据的大文件上做无谓的全量扫描。
const codexMetaScanMaxLines = 100

// parseCodexRolloutMeta 从 rollout JSONL 流中逐行扫描，返回首个元数据行里的
// (session_id, cwd)，以及因解析失败被跳过的行数（供日志体现跳过原因）。
// 注意：消息行 payload 里也有 id（如 msg_xxx / at_xxx），不能当作 session id，
// 因此除 payload.session_id 外，只接受 type=session_meta 行上的 payload.id。
func parseCodexRolloutMeta(r io.Reader) (sid, cwd string, malformedLines int) {
	scanner := bufio.NewScanner(r)
	// session_meta 行可能很长（含 base_instructions，实测可超 20KB），放大缓冲上限
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for lineNo := 1; scanner.Scan(); lineNo++ {
		if lineNo > codexMetaScanMaxLines {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(line), &obj) != nil {
			malformedLines++
			continue
		}
		payload, _ := obj["payload"].(map[string]any)
		if payload == nil {
			continue
		}
		if s, _ := payload["session_id"].(string); s != "" {
			sid = s
		} else if t, _ := obj["type"].(string); t == "session_meta" {
			sid, _ = payload["id"].(string)
		}
		if sid == "" {
			continue
		}
		cwd, _ = payload["cwd"].(string)
		return sid, cwd, malformedLines
	}
	if err := scanner.Err(); err != nil {
		logf("读取 rollout 流中断（已跳过，解析失败 %d 行）: %v", malformedLines, err)
	}
	return "", "", malformedLines
}

func scanCodex() []map[string]string {
	return scanCodexDir(expandHome("~/.codex/sessions"))
}

// scanCodexDir 扫描目录下所有 rollout-*.jsonl，登记 codex 历史 session。
// rollout 是 JSONL：首行为 session_meta 元数据，其后还有大量消息行，
// 必须逐行解析取元数据；整块 json.Unmarshal 会因"多余数据"报错导致整文件被跳过。
func scanCodexDir(root string) []map[string]string {
	var items []map[string]string
	var files []string
	_ = filepath.WalkDir(root, func(cur string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), "rollout-") &&
			strings.HasSuffix(d.Name(), ".jsonl") {
			files = append(files, cur)
		}
		return nil
	})
	sort.Strings(files)
	for _, f := range files {
		handle, err := os.Open(f)
		if err != nil {
			logf("跳过 rollout 文件 %s: %v", f, err)
			continue
		}
		sid, cwd, malformed := parseCodexRolloutMeta(handle)
		handle.Close()
		if sid == "" {
			logf("跳过 rollout 文件 %s: 未找到含 session id 的元数据行（解析失败 %d 行）", f, malformed)
			continue
		}
		firstText, _ := peekJSONL(f, 50)
		lastUsed := ""
		if st, err := os.Stat(f); err == nil {
			lastUsed = ts(st.ModTime())
		}
		items = append(items, map[string]string{
			"agent": "codex", "cli_session_id": sid,
			"project_path": agentsessions.NormalizePath(cwd),
			"topic":        agentsessions.NormalizeTopic(firstText),
			"last_used_at": lastUsed,
		})
	}
	return items
}

func scanCodebuddy() []map[string]string {
	root := expandHome("~/.codebuddy/sessions")
	var items []map[string]string
	files, err := filepath.Glob(filepath.Join(root, "*.json"))
	if err != nil {
		return nil
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(b, &obj) != nil {
			continue
		}
		sid, _ := obj["sessionId"].(string)
		if sid == "" {
			continue
		}
		cwd, _ := obj["cwd"].(string)
		lastUsed := ""
		if started, ok := obj["startedAt"].(float64); ok {
			lastUsed = ts(time.Unix(int64(started/1000), 0))
		} else if st, err := os.Stat(f); err == nil {
			lastUsed = ts(st.ModTime())
		}
		items = append(items, map[string]string{
			"agent": "codebuddy", "cli_session_id": sid,
			"project_path": agentsessions.NormalizePath(cwd),
			"topic":        "",
			"last_used_at": lastUsed,
		})
	}
	return items
}

// scanCodebuddyProjects 扫描 CodeBuddy 的会话记录目录 ~/.codebuddy/projects/<slug>/*.jsonl。
// `~/.codebuddy/sessions/*.json` 只登记存活的交互式 CLI 会话；`codebuddy -p` 无头派发
// 产生的会话仅落在 projects/<slug>/<cli_session_id>.jsonl，之前的 profile_scan 看不到
// 无头会话，兜底时误抓了用户在其它工作目录的交互式会话并绑到命名 session_key 上，
// 导致后续 --resume 报 "No conversation found with session ID"。
func scanCodebuddyProjects() []map[string]string {
	root := expandHome("~/.codebuddy/projects")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var items []map[string]string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		files, gerr := filepath.Glob(filepath.Join(root, entry.Name(), "*.jsonl"))
		if gerr != nil {
			continue
		}
		for _, f := range files {
			st, serr := os.Stat(f)
			if serr != nil || st.Size() == 0 {
				continue // 空文件是尚未写入对话的无效会话
			}
			sid, cwd := agentsessions.ReadCodebuddyJSONLHead(f)
			if sid == "" {
				continue
			}
			// JSONL 头部 cwd 缺失时按目录名反解（去掉路径开头的 /）
			if cwd == "" {
				cwd = "/" + strings.ReplaceAll(entry.Name(), "-", "/")
			}
			items = append(items, map[string]string{
				"agent": "codebuddy", "cli_session_id": sid,
				"project_path": agentsessions.NormalizePath(cwd),
				"topic":        "",
				"last_used_at": ts(st.ModTime()),
			})
		}
	}
	return items
}

// ScanProfileSessions 扫描三个 CLI 的本机既有 session，返回登记条目列表。
func ScanProfileSessions() []map[string]string {
	var items []map[string]string
	for _, scan := range []func() []map[string]string{scanClaude, scanCodex, scanCodebuddy, scanCodebuddyProjects} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[profile-sessions] 扫描异常（跳过该来源）: %v", r)
				}
			}()
			items = append(items, scan()...)
		}()
	}
	// 同一 (agent, cli_session_id) 可能同时出现在 sessions/*.json 与 projects/*.jsonl：
	// 保留最近使用时间更晚、且 project_path 更完整的那条。
	dedup := map[string]map[string]string{}
	var order []string
	for _, it := range items {
		key := it["agent"] + "|" + it["cli_session_id"]
		prev, ok := dedup[key]
		if !ok {
			dedup[key] = it
			order = append(order, key)
			continue
		}
		if it["last_used_at"] > prev["last_used_at"] ||
			(it["last_used_at"] == prev["last_used_at"] && prev["project_path"] == "" && it["project_path"] != "") {
			dedup[key] = it
		}
	}
	items = items[:0]
	for _, key := range order {
		items = append(items, dedup[key])
	}
	// 每 agent 保留最近 N 条
	byAgent := map[string][]map[string]string{}
	var agents []string
	for _, it := range items {
		if _, ok := byAgent[it["agent"]]; !ok {
			agents = append(agents, it["agent"])
		}
		byAgent[it["agent"]] = append(byAgent[it["agent"]], it)
	}
	var result []map[string]string
	for _, agent := range agents {
		lst := byAgent[agent]
		sort.Slice(lst, func(i, j int) bool {
			return lst[i]["last_used_at"] > lst[j]["last_used_at"]
		})
		if len(lst) > MaxSessionsPerAgent {
			lst = lst[:MaxSessionsPerAgent]
		}
		result = append(result, lst...)
	}
	return result
}

// SyncProfileSessions 幂等同步进 agent_sessions 表；返回统计。
func SyncProfileSessions(cfg *config.Config, database *db.DB) map[string]int {
	_ = cfg
	items := ScanProfileSessions()
	stats := map[string]int{"scanned": len(items), "inserted": 0, "refreshed": 0, "skipped": 0}
	for _, it := range items {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[profile-sessions] 登记失败（忽略）%s/%s: %v",
						it["agent"], it["cli_session_id"], r)
				}
			}()
			_, action, err := database.UpsertProfileSession(it["agent"], it["cli_session_id"],
				it["project_path"], it["topic"], it["last_used_at"],
				map[string]any{"source_file": "profile_scan"})
			if err != nil {
				log.Printf("[profile-sessions] 登记失败（忽略）%s/%s: %v",
					it["agent"], it["cli_session_id"], err)
				return
			}
			stats[action]++
		}()
	}
	log.Printf("[profile-sessions] 同步完成 scanned=%d inserted=%d refreshed=%d skipped=%d",
		stats["scanned"], stats["inserted"], stats["refreshed"], stats["skipped"])
	return stats
}

// FallbackScanSessionID 兼容兜底：完成事件 payload 与 CLI 输出都没有 session id 时，
// 才扫描本机既有 session 反查（与 profile_scan 同源）。
// 匹配规则：agent 一致且项目路径必须与本次 cwd 完全一致，再取最近使用的一条；
// 绝不跨工作目录借用别的会话——CodeBuddy/Codex 的 --resume 都按工作目录隔离，
// 跨目录猜中的 id 会在下一轮 --resume 时报 "No conversation found with session ID"
// 且 CLI 以退出码 0 结束（空跑假完成）。主路径始终是事件源头携带 session id。
func FallbackScanSessionID(agent, cwd string) string {
	items := ScanProfileSessions()
	norm := agentsessions.NormalizePath(cwd)
	if norm == "" {
		return ""
	}
	var best map[string]string
	for _, it := range items {
		if it["agent"] != agent || it["cli_session_id"] == "" || it["project_path"] != norm {
			continue
		}
		if best == nil || it["last_used_at"] > best["last_used_at"] {
			best = it
		}
	}
	if best == nil {
		return ""
	}
	return best["cli_session_id"]
}
