// Package agentsessions CLI agent session 复用管理（对应 app/agent_sessions.py）。
//
// session_key 规则：agent + 规范化项目路径 + 归一化任务主题；调度员也可通过
// dispatch 工具的 session_key 参数（或任务文本中的 `[session_key:名字]` 标记）
// 显式指定归属。命中规则（按优先级）：
//  1. 显式 session_key（参数 > 任务文本标记）
//  2. 同一 task_id 关联的 active session
//  3. 追加式表述（"继续/再改/调整/优化一下"…）→ 同 agent 同目录最近 active session
//  4. 摸底登记的既有本机 session（source='profile_scan'）按项目路径 + 主题命中
//  5. 主题完全匹配（归一化后相同）的 active session
//     未命中则新建（首次派发完成后解析/固定 CLI session id 落库）。
package agentsessions

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// 追加式表述：任务以此开头视为对上一件事的继续调整
var followupRe = regexp.MustCompile(
	`^\s*(?:请|帮忙|帮我)?(?:继续|再改|再调整|再优化|再完善|接着改|继续改|继续调整|` +
		`继续完善|继续优化|改一下|调整一下|优化一下|完善一下|还是那个|同上|刚刚那个|` +
		`刚才那个|之前的任务|上一个任务|重做|重新做|重来|改掉|换掉|推翻|换一种|换个)`)

// 任务文本中的显式 session 标记：[session_key:xxx] / session_key=xxx
var keyMarkerRe = regexp.MustCompile(
	`(?i)\[\s*session_key\s*[:：=]\s*([A-Za-z0-9_\-.]+)\s*\]|` +
		`\bsession_key\s*[:：=]\s*([A-Za-z0-9_\-.]+)`)

// 从 CLI 输出解析 session id（codex "session id: uuid"、mock "session_id=..."、
// opcnode/ACP "session_id=ses_…"）
var sessionIDRe = regexp.MustCompile(
	`(?im)^\s*(?:\[?mock\]?\s*)?session[\s_]?id\s*[=:]\s*([0-9a-fA-F][0-9a-fA-F-]{7,63})\s*$`)

var sessionIDInlineRe = regexp.MustCompile(
	`(?i)\bsession[\s_]?id\s*[=:]\s*([0-9a-fA-F][0-9a-fA-F-]{7,63}|\b(?:ses)_[A-Za-z0-9]{8,64})`)

var sesIDRe = regexp.MustCompile(`(?i)\bsession[\s_]?id\s*[=:]\s*(ses_[A-Za-z0-9]{8,64})`)

// resume 失败特征：CLI 不支持 resume / 会话不存在或已失效 → 降级新建。
// 覆盖两类真实案例：
//  1. resume 参数不被支持：unknown option / unexpected argument …
//  2. 会话失效（整机重启后历史 session id 被清理等）：codebuddy
//     "No conversation found with session ID: xxx"——注意这类 CLI 可能以
//     退出码 0 结束、输出仅一行报错；codex 的 "session not found"、
//     "thread/resume failed" 等同类错误也在此扩展匹配。
var resumeFailRe = regexp.MustCompile(
	`(?i)(unknown option|unrecognized option|unknown argument|unrecognized argument|` +
		`no session found|session not found|no such session|not a valid session|` +
		`failed to resume|invalid session|cannot resume|unexpected argument|` +
		`does not belong to cwd|session_load_failed|thread-store conflict|` +
		`already has an active writer|thread/resume failed|` +
		`no conversation found|conversation not found|no such conversation)`)

// ExtractSessionKey 提取任务文本中的显式 session_key 标记，返回 (key, 去除标记后的任务文本)。
func ExtractSessionKey(task string) (string, string) {
	m := keyMarkerRe.FindStringSubmatchIndex(task)
	if m == nil {
		return "", task
	}
	var key string
	if m[2] >= 0 {
		key = task[m[2]:m[3]]
	} else if m[4] >= 0 {
		key = task[m[4]:m[5]]
	}
	key = strings.TrimSpace(key)
	cleaned := strings.TrimSpace(task[:m[0]] + task[m[1]:])
	return key, collapseSpaces(cleaned)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// NormalizePath 规范化项目/工作目录：绝对路径解析，去尾部斜杠。
func NormalizePath(path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "~") {
		if home, err := homeDir(); err == nil {
			path = filepath.Join(home, path[1:])
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return strings.TrimRight(path, "/")
	}
	return abs
}

// NormalizeTopic 归一化任务主题：小写、压空白、去结尾标点、截前 120 字符。
func NormalizeTopic(task string) string {
	text := collapseSpaces(strings.ToLower(strings.TrimSpace(task)))
	text = strings.Trim(text, "。，,．.！!？?：:；;、~～ ")
	r := []rune(text)
	if len(r) > 120 {
		text = string(r[:120])
	}
	return text
}

// TopicIsFollowup 是否追加式表述。
func TopicIsFollowup(task string) bool {
	return followupRe.MatchString(strings.TrimSpace(task))
}

// MakeSessionKey agent + 规范化路径 + 主题摘要（sha1 前 12 位）。
func MakeSessionKey(agent, projectPath, topic string) string {
	digest := sha1.Sum([]byte(topic))
	return fmt.Sprintf("%s|%s|%s", agent, NormalizePath(projectPath), hex.EncodeToString(digest[:])[:12])
}

// NamedSessionKey 命名会话 key。
func NamedSessionKey(agent, name string) string {
	return agent + "|named|" + name
}

// GenerateCLISessionID 预生成固定 session id（uuid4 形态）。
func GenerateCLISessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	h := hex.EncodeToString(b)
	// uuid4 格式：8-4-4-4-12
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// ParseCLISessionID 从 CLI 输出解析 session id；解析不到返回空串。
// 报错行（如 "No conversation found with session ID: <uuid>"）必须跳过：
// 其中的 uuid 是失效的旧 id，不是本次新建会话的 id，误解析会把它重新写回
// 复用表并继续中毒下一轮派发。
func ParseCLISessionID(output string) string {
	if output == "" {
		return ""
	}
	for _, line := range strings.Split(output, "\n") {
		if LooksLikeResumeFailure(line) {
			continue
		}
		if m := sesIDRe.FindStringSubmatch(line); m != nil {
			return m[1]
		}
		for _, re := range []*regexp.Regexp{sessionIDRe, sessionIDInlineRe} {
			if m := re.FindStringSubmatch(line); m != nil && m[1] != "" {
				return m[1]
			}
		}
	}
	return ""
}

// LooksLikeResumeFailure 输出是否命中 resume 失败特征。
func LooksLikeResumeFailure(output string) bool {
	return resumeFailRe.MatchString(output)
}

// LooksLikeInvalidSession 输出是否命中"会话失效"特征（resume 不被支持，
// 或会话不存在/已被清理，如 codebuddy "No conversation found with session ID"）。
// 失效会话自动兜底据此判定：命中即不得按 done 收尾，应丢弃失效 session_id
// 并用全新会话重试。同类错误特征在 resumeFailRe 中统一扩展。
func LooksLikeInvalidSession(output string) bool {
	return LooksLikeResumeFailure(output)
}

// Resolved resolve_session 的结果（命中复用 / 新建计划）。
type Resolved struct {
	Reused       bool
	Reason       string
	SessionRow   *db.AgentSession
	CLISessionID string
	SessionKey   string
	Topic        string
	Agent        string
	ProjectPath  string
	CanResume    bool
}

// ResolveSession 派发前解析：命中返回 reused=true；否则返回新建计划。
// explicitSessionID 非空时优先级最高：按实际 CLI 会话 id（codex thread id 等）
// 直接续接——复用表有该 id 就复用该行；没有（外部会话 / 未被 hook 登记过）
// 也按该 id 直接 resume，session_key 落成 agent|profile|<id> 与 hook 登记同构，
// 后续同一会话的事件/派发会在同一行收敛。
func ResolveSession(database *db.DB, cfg *config.Config, agent, task string,
	taskID string, projectPath, explicitKey, explicitSessionID string, forceNew bool) (*Resolved, error) {
	keyParam, cleaned := ExtractSessionKey(task)
	if explicitKey == "" {
		explicitKey = keyParam
	}
	explicitKey = strings.TrimSpace(explicitKey)
	explicitSessionID = strings.TrimSpace(explicitSessionID)
	topic := NormalizeTopic(cleaned)
	path := NormalizePath(projectPath)
	spec, ok := cfg.AgentSpecs()[agent]
	if !ok {
		spec = &config.AgentSpec{}
	}
	var sess *config.AgentSessionSpec
	if spec != nil {
		sess = spec.Session
	}
	canResume := cfg.SessionReuseEnabled && sess != nil && len(sess.ResumeArgv) > 0

	defaultKey := MakeSessionKey(agent, path, topic)
	if explicitKey != "" {
		defaultKey = NamedSessionKey(agent, explicitKey)
	}
	plan := &Resolved{
		Reused: false, Reason: "new", CLISessionID: "",
		SessionKey: defaultKey, Topic: topic, Agent: agent,
		ProjectPath: path, CanResume: canResume,
	}
	if !canResume || forceNew {
		return plan, nil
	}

	validateHit := func(hit *Resolved) (*Resolved, error) {
		if hit == nil {
			return nil, nil
		}
		if agent == "codebuddy" {
			effectiveCwd, verr := ResolveCodebuddyResumeCwd(database, hit.SessionKey, hit.CLISessionID, hit.ProjectPath, path)
			if verr != nil {
				return nil, verr
			}
			hit.ProjectPath = effectiveCwd
		}
		return hit, nil
	}

	// 0. 显式 session_id：直接按会话 id 续接（session_key 与其同传时也以它优先）
	if explicitSessionID != "" {
		row, err := database.FindActiveSessionByCLISessionID(agent, explicitSessionID)
		if err != nil {
			return nil, err
		}
		if row != nil && row.CLISessionID != nil && *row.CLISessionID != "" {
			// 用户显式点名该会话：不受 fresh() 复用期限制
			return validateHit(&Resolved{
				Reused: true, Reason: "session_id", SessionRow: row,
				CLISessionID: *row.CLISessionID, SessionKey: row.SessionKey,
				Topic: row.Topic, Agent: row.Agent, ProjectPath: row.ProjectPath,
				CanResume: canResume,
			})
		}
		unregisteredPath := path
		if agent == "codebuddy" {
			// 未登记外部会话无库内绑定目录，传空串交由 ResolveCodebuddyResumeCwd 走兼容解析
			unregisteredPath = ""
		}
		return validateHit(&Resolved{
			Reused: true, Reason: "session_id", CLISessionID: explicitSessionID,
			SessionKey: agent + "|profile|" + explicitSessionID,
			Topic:      topic, Agent: agent, ProjectPath: unregisteredPath, CanResume: canResume,
		})
	}
	// 1. 显式 session_key（命名会话）
	if explicitKey != "" {
		row, err := database.FindActiveSessionByKey(NamedSessionKey(agent, explicitKey))
		if err != nil {
			return nil, err
		}
		if hit := reuseResult(row, "explicit_key"); hit != nil {
			return validateHit(hit)
		}
	}
	// 2. 同一 task_id 关联
	if taskID != "" {
		row, err := database.FindActiveSessionByTask(agent, taskID)
		if err != nil {
			return nil, err
		}
		if hit := reuseResult(row, "same_task"); hit != nil {
			return validateHit(hit)
		}
	}
	// Codex / CodeBuddy 的空主题 hook/profile 可能来自临时或其它任务会话。
	// 优先匹配实际派发的主题，不能让同目录的任意 hook/profile 抢走命名绑定。
	if agent == "codex" || agent == "codebuddy" {
		if explicitKey != "" {
			return plan, nil
		}
		row, err := database.FindActiveSessionByKey(defaultKey)
		if err != nil {
			return nil, err
		}
		if hit := reuseResult(row, "topic"); hit != nil {
			return validateHit(hit)
		}
	}
	// 3. 追加式表述 → 同 agent 同目录最近 active session
	if TopicIsFollowup(cleaned) {
		row, err := database.FindRecentActiveSession(agent, path)
		if err != nil {
			return nil, err
		}
		if hit := reuseResult(row, "followup"); hit != nil {
			return validateHit(hit)
		}
	}
	// 4. 摸底登记的既有本机 session
	row, err := database.FindProfileSession(agent, path, topic)
	if err != nil {
		return nil, err
	}
	if hit := reuseResult(row, "profile_scan"); hit != nil && ((agent != "codex" && agent != "codebuddy") || row.Topic != "") {
		return validateHit(hit)
	}
	if agent == "codex" || agent == "codebuddy" {
		return plan, nil
	}
	// 5. 主题完全匹配
	row, err = database.FindActiveSessionByKey(defaultKey)
	if err != nil {
		return nil, err
	}
	if hit := reuseResult(row, "topic"); hit != nil {
		return validateHit(hit)
	}
	return plan, nil
}

func reuseResult(row *db.AgentSession, reason string) *Resolved {
	if row == nil || row.CLISessionID == nil || *row.CLISessionID == "" || !fresh(row) {
		return nil
	}
	return &Resolved{
		Reused: true, Reason: reason, SessionRow: row,
		CLISessionID: *row.CLISessionID, SessionKey: row.SessionKey,
		Topic: row.Topic, Agent: row.Agent, ProjectPath: row.ProjectPath,
	}
}

// fresh active session 是否仍在复用期内（last_used_at 未超 N 天；0 = 永不过期）。
func fresh(row *db.AgentSession) bool {
	days := config.Load().CLISessionReuseDays
	if days <= 0 {
		return true
	}
	last, err := time.Parse("2006-01-02T15:04:05", row.LastUsedAt)
	if err != nil {
		if last, err = time.Parse("2006-01-02T15:04:05.999999", row.LastUsedAt); err != nil {
			return false
		}
	}
	return time.Since(last) <= time.Duration(days*24*float64(time.Hour))
}

// RecordUsage 执行结束后落库：新建 → 插入；复用 → 更新 last_used_at/复用计数。
func RecordUsage(database *db.DB, resolved *Resolved, cliSessionID string,
	taskID string, messageID *int64) *int64 {
	if cliSessionID == "" {
		return nil
	}
	var taskPtr *string
	if taskID != "" {
		taskPtr = &taskID
	}
	id, err := database.UpsertAgentSession(resolved.Agent, resolved.SessionKey,
		strPtrOrNil(cliSessionID), NormalizePath(resolved.ProjectPath),
		resolved.Topic, taskPtr, messageID)
	if err != nil {
		fmtOut("[agent-sessions] session 落库失败（忽略）: %v\n", err)
		return nil
	}
	return &id
}

// MarkResumeFailed resume 失败 → 关闭该 session，后续派发走新建。
func MarkResumeFailed(database *db.DB, resolved *Resolved) {
	if resolved.SessionRow == nil {
		return
	}
	if _, err := database.CloseAgentSession(resolved.SessionRow.ID, "resume_failed"); err != nil {
		fmtOut("[agent-sessions] 关闭失败 session 时出错（忽略）: %v\n", err)
		return
	}
	fmtOut("[agent-sessions] session 复用失败已关闭 id=%d cli_session_id=%s\n",
		resolved.SessionRow.ID, strOrEmpty(resolved.SessionRow.CLISessionID))
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func homeDir() (string, error) {
	return osUserHomeDir()
}
