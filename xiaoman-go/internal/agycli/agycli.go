// Package agycli 把 Google Antigravity CLI（`agy --print`）包装成小满派发基建的
// 标准一次性 CLI 形态（stdin 读任务 + stdout 首行 session_id=... 与正文 + 退出码）。
//
// 相比 `agy acp`，直接走 `agy --print` 支持显式传入 `--project <projectId>`，
// 让小满派发的对话归入 Web 端对应的 Project，而不是全部堆在 CLI Project 下。
// 启动前自动从本机 `~/.gemini/antigravity-cli/cache/conversation_metadata.json`
// 按 cwd 匹配已有 ProjectID，无需手工维护映射表；同时将 `conversation_id` 以
// `session_id=<id>` 打印到 stdout 首行，所有诊断信息写到 stderr，无缝复用小满
// 现有的历史会话续接机制（--resume）。
package agycli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Options agy-cli 子命令参数。
type Options struct {
	Cwd          string
	Resume       string
	Model        string
	Project      string // 显式指定 project id/name；为空时按 cwd 自动查找
	Command      string // 覆盖可执行程序，默认 "agy"
	MetadataPath string // 测试注入用；为空时读本机默认路径

	// Stdin / Stdout / Stderr 允许单测注入流；nil 时回退 os.Stdin / os.Stdout / os.Stderr。
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

type agyJSONResult struct {
	ConversationID  string         `json:"conversation_id"`
	Status          string         `json:"status"`
	Response        string         `json:"response"`
	Error           string         `json:"error"`
	FinishedReason  string         `json:"finished_reason"`
	DurationSeconds float64        `json:"duration_seconds"`
	NumTurns        int            `json:"num_turns"`
	Usage           map[string]any `json:"usage"`
}

// Run 执行一次 agy CLI 调用并返回退出码。
//
// 输出契约：
//   - stdout 首行严格输出 `session_id=<conversation_id>`（若获取到），随后输出正文响应；
//   - 所有 `[agy-cli]` 诊断与错误信息输出到 stderr，且在 `session_id=` 写出之后再刷出，
//     保证无论单独读 stdout 还是 hook-runner 合并 stdout+stderr 日志，首行均为 session_id=。
func Run(opts Options) int {
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	taskB, _ := io.ReadAll(stdin)
	task := string(taskB)
	if strings.TrimSpace(task) == "" {
		fmt.Fprintln(stderr, "[agy-cli] 任务为空（stdin 无内容），退出")
		return 1
	}

	cwd := normalizePath(opts.Cwd)
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		fmt.Fprintf(stderr, "[agy-cli] --cwd 不存在: %s\n", cwd)
		return 1
	}

	bin := strings.TrimSpace(opts.Command)
	if bin == "" {
		bin = "agy"
	}

	var diagBuf bytes.Buffer
	flushDiag := func() {
		if diagBuf.Len() > 0 {
			_, _ = stderr.Write(diagBuf.Bytes())
			diagBuf.Reset()
		}
	}

	projectID := strings.TrimSpace(opts.Project)
	if projectID == "" {
		projectID = ResolveProjectID(cwd, opts.MetadataPath)
	}
	if projectID != "" {
		fmt.Fprintf(&diagBuf, "[agy-cli] cwd=%s 匹配到 project=%s\n", cwd, projectID)
	} else {
		fmt.Fprintf(&diagBuf, "[agy-cli] cwd=%s 未匹配到已有 project，使用默认项目\n", cwd)
	}

	model := strings.TrimSpace(opts.Model)
	resumeID := strings.TrimSpace(opts.Resume)
	isNewSession := resumeID == ""

	res, rawOut, stderrText, exitCode, err := execAgyHook(bin, cwd, projectID, model, resumeID, task)
	if isResumeSessionInvalid(res, stderrText, exitCode, err, resumeID) {
		// 仅在明确判定「被续接的 session 失效」时，才抛弃旧 session 降级新建重试；
		// 其它错误（鉴权、命令不存在、任务执行报错等）一律如实向上报错。
		reason := resumeErrorReason(res, stderrText, err)
		fmt.Fprintf(&diagBuf, "[agy-cli] session_load_failed: resume=%s exit=%d reason=%s\n", resumeID, exitCode, reason)
		fmt.Fprintln(&diagBuf, "[agy-cli] 降级为新建 session（本任务继续执行，不中断）")
		isNewSession = true
		res, rawOut, stderrText, exitCode, err = execAgyHook(bin, cwd, projectID, model, "", task)
	}

	// 1) 若拿到有效 conversation_id，务必作为 stdout 首行输出
	succeeded := err == nil && exitCode == 0 && !isJSONError(res)
	convID := ""
	if res != nil {
		convID = strings.TrimSpace(res.ConversationID)
	}
	if convID != "" {
		fmt.Fprintf(stdout, "session_id=%s\n", convID)
		// 仅在新建会话且任务成功时，尽力而为通过本机 ConversationService 写入中文标题，覆盖后台自动英文摘要；
		// 当调用方注入自定义 Command（如单测 fake-agy）时跳过真实 HTTP 请求。
		if isNewSession && succeeded && strings.TrimSpace(opts.Command) == "" {
			if title := deriveTitle(task); title != "" {
				if terr := setTitleHook(convID, title); terr != nil {
					fmt.Fprintf(&diagBuf, "[agy-cli] 设置中文标题失败（不影响任务）: %v\n", terr)
				}
			}
		}
	}
	// 2) 在 session_id= 之后将诊断信息刷到 stderr（不污染 stdout，且合并日志中也不抢首行）
	flushDiag()

	// 3) 输出响应正文到 stdout
	if res != nil && res.Response != "" {
		fmt.Fprint(stdout, res.Response)
		if !strings.HasSuffix(res.Response, "\n") {
			fmt.Fprintln(stdout)
		}
	} else if res == nil && rawOut != "" {
		// 非 JSON 输出时原样兜底打印到 stdout
		fmt.Fprintln(stdout, rawOut)
	}

	// 4) 错误处理与退出码
	if err != nil {
		fmt.Fprintf(stderr, "[agy-cli] ❌ %v\n", err)
		if res != nil && strings.TrimSpace(res.Error) != "" {
			fmt.Fprintf(stderr, "[agy-cli] error: %s\n", strings.TrimSpace(res.Error))
		}
		if strings.TrimSpace(stderrText) != "" {
			fmt.Fprintf(stderr, "[agy-cli] stderr: %s\n", strings.TrimSpace(stderrText))
		}
		if exitCode != 0 {
			return exitCode
		}
		return 1
	}
	if isJSONError(res) {
		fmt.Fprintf(stderr, "[agy-cli] ❌ status=%s error=%s\n", res.Status, res.Error)
		if strings.TrimSpace(stderrText) != "" {
			fmt.Fprintf(stderr, "[agy-cli] stderr: %s\n", strings.TrimSpace(stderrText))
		}
		if exitCode != 0 {
			return exitCode
		}
		return 1
	}
	if exitCode != 0 {
		if strings.TrimSpace(stderrText) != "" {
			fmt.Fprintf(stderr, "[agy-cli] stderr: %s\n", strings.TrimSpace(stderrText))
		}
		return exitCode
	}
	return 0
}

// setTitleHook 允许同包单测验证标题写入交互，默认指向真实的 setConversationTitle。
var setTitleHook = setConversationTitle

// execAgyHook 允许同包单测统计启动尝试次数，默认指向真实的 execAgy。
var execAgyHook = execAgy

var (
	// 情况 1a：主语直接紧跟失效谓词（不夹杂任意词，防止把 "session cookie is invalid" 中的 "cookie" 误当成 ID）
	sessionSubjectDirectInvalidRe = regexp.MustCompile(
		`(?i)\b(?:conversation|session)(?:\s+id)?\s+(?:is\s+)?(?:not\s+found|does\s+not\s+exist|expired|deleted|corrupt(?:ed)?|invalid|missing|unavailable)\b`,
	)
	// 情况 1b：主语后带引号包裹的会话 ID 再紧跟失效谓词（匹配 agy 实测格式：conversation "<id>" not found）
	sessionQuotedIDInvalidRe = regexp.MustCompile(
		`(?i)\b(?:conversation|session)(?:\s+id)?\s+["'` + "`" + `][a-z0-9._:-]+["'` + "`" + `]\s+(?:is\s+)?(?:not\s+found|does\s+not\s+exist|expired|deleted|corrupt(?:ed)?|invalid|missing|unavailable)\b`,
	)
	// 情况 2a：失效谓词紧跟 conversation/session
	sessionPredicateInvalidRe = regexp.MustCompile(
		`(?i)\b(?:no\s+such|unknown|invalid|expired|deleted|corrupt(?:ed)?|missing)\s+(?:the\s+)?(?:conversation|session)(?:\s+id)?\b`,
	)
	// 情况 2b：no conversation/session found（匹配 agy 实测格式：No conversation found with session ID: <id>）
	sessionNoFoundRe = regexp.MustCompile(
		`(?i)\bno\s+(?:matching\s+)?(?:conversation|session)(?:\s+id)?\s+(?:was\s+)?found\b`,
	)
	// 情况 3：明确无法加载/找到会话本身
	sessionLoadFailRe = regexp.MustCompile(
		`(?i)\b(?:(?:failed|unable)\s+to|cannot)\s+(?:load|find)\s+(?:the\s+)?(?:conversation|session)\b`,
	)
	// 明确的非会话错误信号：一旦在 JSON error 或 stderr 任一行/任意位置出现，
	// 作为跨日志整体 veto 直接否决降级、原样透传错误，绝不允许被另一行的会话加载文案掩盖。
	nonSessionErrorRe = regexp.MustCompile(
		`(?i)(?:\b(?:model|auth(?:entication|orization)?|unauthorized|forbidden|credential(?:s)?|oauth|login|token|cookie|api[\s_-]?key|rate[\s_-]?limit(?:ed)?|quota|too\s+many\s+requests|timeout|timed\s+out|network|connection\s+(?:refused|reset|closed)|invalid\s+(?:flag|argument|option)|unknown\s+flag|flag\s+needs\s+an\s+argument|permission\s+denied|bad\s+request)\b|\b(?:401|403|429|502|503|504)\b)`,
	)
)

// isJSONError 判断 agy 返回的结构化 JSON 是否表示失败（即使进程退出码为 0）。
func isJSONError(res *agyJSONResult) bool {
	if res == nil {
		return false
	}
	if res.Status != "" && !strings.EqualFold(res.Status, "SUCCESS") {
		return true
	}
	if strings.TrimSpace(res.Error) != "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(res.FinishedReason), "error") {
		return true
	}
	return false
}

// matchesSessionInvalidText 校验文本是否包含权威的「会话失效」结构化证据：
//  1. 跨行整体 veto：只要整段文本任一行出现明确非会话错误信号，立即返回 false；
//  2. 逐行匹配：绝不跨行拼接关键词，仅接受主语与失效谓词紧邻绑定的权威正则。
func matchesSessionInvalidText(text, resumeID string) bool {
	if nonSessionErrorRe.MatchString(text) {
		return false
	}
	var exactIDRe *regexp.Regexp
	if resumeID != "" {
		quoted := regexp.QuoteMeta(resumeID)
		exactIDRe = regexp.MustCompile(
			`(?i)\b(?:conversation|session)(?:\s+id)?\s+["'` + "`" + `]?` + quoted + `["'` + "`" + `]?\s+(?:is\s+)?(?:not\s+found|does\s+not\s+exist|expired|deleted|corrupt(?:ed)?|invalid|missing|unavailable)\b`,
		)
	}
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if sessionSubjectDirectInvalidRe.MatchString(line) ||
			sessionQuotedIDInvalidRe.MatchString(line) ||
			(exactIDRe != nil && exactIDRe.MatchString(line)) ||
			sessionPredicateInvalidRe.MatchString(line) ||
			sessionNoFoundRe.MatchString(line) ||
			sessionLoadFailRe.MatchString(line) {
			return true
		}
	}
	return false
}

// isResumeSessionInvalid 精确判定本次 --resume 调用是否因为「目标历史会话失效/不存在」而失败。
//
// 最终统一判定规则（方案 A·保留跨流非会话错误否决，按以下严格顺序执行）：
//  1. 必须处于 --resume 调用且确属失败态（排除非 ExitError 的命令启动失败，以及 JSON status=SUCCESS 且无 error）；
//     退出码为 0 但 JSON 状态异常（isJSONError）按 JSON error 路径处理；
//  2. 跨流非会话错误否决（先于会话失效判定）：分别检查 JSON error 与 stderr 任一行/任意位置是否包含明确非会话错误信号
//     （模型、鉴权/token/cookie、权限、限流、网络、参数错误等），任一命中即全局否决降级、透传原文并保留非零退出码
//     （stderr 中的非会话错误对 JSON 会话失效具有否决权）；
//  3. 不跨流拼接的会话失效匹配：通过上述否决检查后，若结构化 JSON error 非空，则仅对 JSON error 逐行匹配
//     主语与失效谓词紧邻绑定的权威正则（绝不与 stderr 拼词）；
//  4. 仅当无结构化 JSON error（无 JSON 或 JSON error 为空）时，才对 stderr 逐行匹配会话失效正则。
func isResumeSessionInvalid(res *agyJSONResult, stderrText string, exitCode int, err error, resumeID string) bool {
	if resumeID == "" {
		return false
	}
	// 非子进程退出错误（例如二进制不存在/权限不足/无法启动），绝不降级
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return false
		}
	}
	// JSON 明确报告 SUCCESS 且无 error 时绝不视为会话加载失败
	if res != nil && res.Status != "" && strings.EqualFold(res.Status, "SUCCESS") && strings.TrimSpace(res.Error) == "" {
		return false
	}
	// 判断本次调用是否确实处于失败状态（含 exitCode==0 但 JSON 报失败）
	if exitCode == 0 && err == nil && !isJSONError(res) {
		return false
	}

	// 跨日志整体 veto：无论 JSON error 还是 stderr 任一行/任意位置出现明确非会话错误
	// （鉴权/模型/权限/限流/网络/参数等），一律否决降级并透传原始错误。
	if res != nil && nonSessionErrorRe.MatchString(res.Error) {
		return false
	}
	if nonSessionErrorRe.MatchString(stderrText) {
		return false
	}

	// 权威来源优先：JSON 已给出结构化 error 时，只判 JSON error，绝不混入 stderr
	if res != nil && strings.TrimSpace(res.Error) != "" {
		return matchesSessionInvalidText(res.Error, resumeID)
	}

	// 仅在缺失结构化 JSON error 时，才逐行检查 stderr
	if strings.TrimSpace(stderrText) == "" {
		return false
	}
	return matchesSessionInvalidText(stderrText, resumeID)
}

func resumeErrorReason(res *agyJSONResult, stderrText string, err error) string {
	if res != nil && strings.TrimSpace(res.Error) != "" {
		return strings.TrimSpace(res.Error)
	}
	if s := strings.TrimSpace(stderrText); s != "" {
		return s
	}
	if err != nil {
		return err.Error()
	}
	return "unknown"
}

func execAgy(bin, cwd, projectID, model, resumeID, task string) (*agyJSONResult, string, string, int, error) {
	args := []string{"--dangerously-skip-permissions", "--output-format", "json"}
	if projectID != "" {
		args = append(args, "--project", projectID)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if resumeID != "" {
		args = append(args, "--resume", resumeID)
	}
	args = append(args, "--print="+task)

	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "AGENT_HUB_MANAGED=1")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	exitCode := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			return nil, "", stderr.String(), 1, runErr
		}
	}

	rawOut := strings.TrimSpace(stdout.String())
	if rawOut == "" {
		return nil, "", stderr.String(), exitCode, runErr
	}
	var res agyJSONResult
	if jerr := json.Unmarshal([]byte(rawOut), &res); jerr != nil {
		return nil, rawOut, stderr.String(), exitCode, runErr
	}
	return &res, rawOut, stderr.String(), exitCode, runErr
}
