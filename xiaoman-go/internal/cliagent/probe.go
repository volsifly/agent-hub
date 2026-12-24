package cliagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"xiaoman/internal/config"
)

// Read only known model fields. Never return raw config, stderr, or command output.
func nativeModels(n string) (string, string) {
	home, _ := os.UserHomeDir()
	root := os.Getenv("XDG_CONFIG_HOME")
	if root == "" {
		root = filepath.Join(home, ".config")
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(home, ".local/state")
	}
	var file, recent string
	switch n {
	case "opcnode":
		file = filepath.Join(root, "opencode/opencode.json")
		if path := os.Getenv("OPENCODE_CONFIG"); path != "" {
			file = path
		}
		var history struct {
			Recent []struct{ ProviderID, ModelID string }
		}
		if b, err := os.ReadFile(filepath.Join(state, "opencode/model.json")); err == nil && json.Unmarshal(b, &history) == nil && len(history.Recent) > 0 {
			r := history.Recent[0]
			if modelID.MatchString(r.ProviderID + "/" + r.ModelID) {
				recent = r.ProviderID + "/" + r.ModelID
			}
		}
	case "codebuddy":
		file = filepath.Join(home, ".codebuddy/settings.json")
	case "antigravity":
		file = filepath.Join(home, ".gemini/antigravity-cli/settings.json")
	case "omp":
		b, _ := os.ReadFile(filepath.Join(home, ".omp/agent/config.yml"))
		var roles bool
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if !strings.HasPrefix(line, " ") {
				roles = strings.TrimSpace(line) == "modelRoles:"
				continue
			}
			if roles && strings.HasPrefix(line, "  default:") {
				value, _, _ := strings.Cut(strings.TrimPrefix(line, "  default:"), " #")
				value = strings.Trim(strings.TrimSpace(value), string([]byte{34, 39}))
				if modelID.MatchString(value) {
					return value, ""
				}
			}
		}
		return "", ""
	case "claude":
		file = filepath.Join(home, ".claude/settings.json")
	case "pi":
		file = filepath.Join(home, ".pi/agent/settings.json")
	case "codex":
		dir := os.Getenv("CODEX_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".codex")
		}
		b, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
		m := regexp.MustCompile(`(?m)^\s*model\s*=\s*["']([^"']+)["']`).FindStringSubmatch(strings.SplitN(string(b), "\n[", 2)[0])
		if len(m) > 1 && modelID.MatchString(m[1]) {
			return m[1], ""
		}
		return "", ""
	default:
		return "", ""
	}
	var cfg struct{ Model, DefaultProvider, DefaultModel string }
	if b, err := os.ReadFile(file); err == nil && json.Unmarshal(b, &cfg) == nil {
		if n == "pi" && cfg.DefaultModel != "" {
			cfg.Model = cfg.DefaultModel
			if cfg.DefaultProvider != "" {
				cfg.Model = cfg.DefaultProvider + "/" + cfg.Model
			}
		}
		if modelID.MatchString(cfg.Model) {
			return cfg.Model, recent
		}
	}
	return "", recent
}
func RuntimeInfo(c *config.Config, n string) map[string]any {
	if commands[n] == "" {
		return nil
	}
	v, err := LoadRuntime(c, n)
	path, lookupErr := exec.LookPath(v.executable(n))
	if lookupErr != nil {
		path = ""
	}
	native, recent := nativeModels(n)
	fallback := (&Engine{cfg: c}).dispatchModel(n, "")
	info := map[string]any{"settings": v, "path": path, "native": native, "recent": recent, "fallback": fallback, "shared": n == "codex" && c.CodexMode == "appserver", "catalog": n == "opcnode" || n == "omp" || n == "antigravity" || n == "pi"}
	if err != nil {
		info["settings"] = Runtime{}
		info["warning"] = err.Error()
	}
	return info
}

type limitedOutput struct{ buf bytes.Buffer }

func (b *limitedOutput) String() string { return b.buf.String() }

func (b *limitedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if left := (1 << 20) - b.buf.Len(); left > 0 {
		_, _ = b.buf.Write(p[:min(left, n)])
	}
	return n, nil
}

var actualLine = regexp.MustCompile(`(?m)^\[acp\] (?:会话模型|实际生效模型)：([^\r\n]+)`)
var okLine = regexp.MustCompile(`(?m)^\s*OK\s*$`)
var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")
var statusCode = regexp.MustCompile(`\b(401|403|429)\b`)
var busy = make(chan struct{}, 2)

func Probe(ctx context.Context, c *config.Config, n string, catalog bool) (map[string]any, error) {
	if commands[n] == "" || !c.AgentEnabled(n) {
		return nil, errors.New("请先启用该 Agent")
	}
	if n == "codex" && c.CodexMode == "appserver" {
		return nil, errors.New("共享 Codex 服务不支持独立 CLI 探测")
	}
	select {
	case busy <- struct{}{}:
		defer func() { <-busy }()
	default:
		return nil, errors.New("已有两个检测任务，请稍后再试")
	}
	v, err := LoadRuntime(c, n)
	if err != nil {
		return nil, err
	}
	env, err := v.environment(c)
	if err != nil {
		return nil, err
	}
	if _, err = exec.LookPath(v.executable(n)); err != nil {
		return nil, errors.New("未找到 Agent 可执行文件")
	}
	dir, err := os.MkdirTemp("", "xiaoman-agent-check-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	e := &Engine{cfg: c}
	model := v.choose("", e.dispatchModel(n, ""))
	argv := e.runtimeArgv(v, c.AgentSpecs()[n], n, dir, "", false, model)
	timeout := 90 * time.Second
	if catalog {
		timeout = 25 * time.Second
		switch n {
		case "omp", "opcnode", "antigravity":
			argv = []string{v.executable(n), "models"}
		case "pi":
			argv = []string{v.executable(n), "--list-models"}
		default:
			return nil, errors.New("该 CLI 未提供模型列表，请手动填写")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Env = append(env, "XIAOMAN_DISPATCHED=1", "AGENT_HUB_MANAGED=1")
	if !catalog {
		cmd.Stdin = strings.NewReader("Do not use tools or access files. Reply with exactly OK.\n")
	}
	var out, diagnostics limitedOutput
	cmd.Stdout = &out
	cmd.Stderr = &diagnostics
	start := time.Now()
	err = cmd.Run()
	if ctx.Err() != nil {
		return nil, errors.New("检测超时或已取消")
	}
	stdout := ansi.ReplaceAllString(out.String(), "")
	details := strings.ToLower(stdout + "\n" + diagnostics.String())
	result := map[string]any{"elapsed": time.Since(start).Milliseconds(), "requested": model}
	if m := actualLine.FindStringSubmatch(stdout); len(m) > 1 && modelID.MatchString(m[1]) {
		result["actual"] = m[1]
	}
	if config.IsACPAgent(n) && !catalog {
		result["initialized"] = strings.Contains(stdout, "[acp] initialize ok")
		result["session"] = strings.Contains(stdout, "[acp] session new ok")
	}
	if catalog && err == nil {
		seen := map[string]bool{}
		models := []string{}
		for _, line := range strings.Split(stdout, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			id := fields[0]
			if strings.EqualFold(id, "provider") || strings.EqualFold(id, "model") || strings.EqualFold(id, "error") {
				continue
			}
			if n == "pi" && len(fields) > 1 && !strings.Contains(id, "/") {
				id += "/" + fields[1]
			}
			if !modelID.MatchString(id) || seen[id] || n == "opcnode" && !strings.Contains(id, "/") || strings.Contains(id, "://") {
				continue
			}
			seen[id] = true
			models = append(models, id)
		}
		if len(models) == 0 {
			return nil, errors.New("未识别到可用模型，可手动填写")
		}
		slices.Sort(models)
		return map[string]any{"models": models}, nil
	}
	reason := ""
	code := statusCode.FindString(details)
	switch {
	case strings.Contains(details, "模型设置失败"):
		reason = "模型切换失败，请检查模型 ID 和权限"
	case code == "429" || strings.Contains(details, "rate limit"):
		reason = "请求受限，请稍后重试"
	case strings.Contains(details, "not available in your country") || strings.Contains(details, "unsupported_country"):
		reason = "当前地区不可用，请检查出口网络或更换模型"
	case code == "403":
		reason = "访问被拒绝（403），请检查模型权限和网络出口"
	case strings.Contains(details, "authentication required") || code == "401":
		reason = "供应商鉴权失败，请核对模型、账号权限和网络出口"
	case strings.Contains(details, "econnrefused") || strings.Contains(details, "connection refused"):
		reason = "连接被拒绝，请检查代理和网络"
	case err != nil:
		reason = "CLI 执行失败，请检查安装和运行配置"
	case !okLine.MatchString(stdout):
		reason = "未收到预期的 OK 回复，不能确认调用成功"
	}
	result["ok"] = reason == ""
	result["reason"] = reason
	if catalog {
		return nil, errors.New(reason)
	}
	return result, nil
}
