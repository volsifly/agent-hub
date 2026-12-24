package cliagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"xiaoman/internal/cliproc"
	"xiaoman/internal/config"
)

// Runtime contains overrides only. An absent file preserves the legacy launch.
type Runtime struct {
	Binary string `json:"binary"`
	Mode   string `json:"mode"` // default, native, fixed
	Model  string `json:"model"`
	Proxy  string `json:"proxy"` // inherit, direct, shared, custom
	URL    string `json:"url"`   // never stores credentials
}

var commands = map[string]string{"opcnode": "opencode", "omp": "omp", "pi": "pi", "antigravity": "agy", "codebuddy": "codebuddy", "claude": "claude", "codex": "codex"}
var modelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/@+ -]{0,199}$`)

func runtimePath(c *config.Config, n string) string {
	return filepath.Join(c.DataDir, "agent-runtime", n+".json")
}
func LoadRuntime(c *config.Config, n string) (Runtime, error) {
	var v Runtime
	if commands[n] == "" || c.DataDir == "" {
		return v, nil
	}
	b, err := os.ReadFile(runtimePath(c, n))
	if errors.Is(err, os.ErrNotExist) {
		return v, nil
	}
	if err != nil || json.Unmarshal(b, &v) != nil {
		return v, errors.New("读取 Agent 运行配置失败")
	}
	return v, v.validate(n)
}
func (v Runtime) validate(n string) error {
	if commands[n] == "" {
		return errors.New("不支持的 Agent")
	}
	if v.Binary != "" {
		if !filepath.IsAbs(v.Binary) || filepath.Base(v.Binary) != commands[n] || strings.ContainsAny(v.Binary, "\r\n\x00") {
			return fmt.Errorf("请选择名为 %s 的绝对路径", commands[n])
		}
		if _, err := exec.LookPath(v.Binary); err != nil {
			return errors.New("可执行文件不存在或没有执行权限")
		}
	}
	switch v.Mode {
	case "", "default", "native":
		if v.Model != "" {
			return errors.New("仅指定模型模式可填写模型")
		}
	case "fixed":
		if !modelID.MatchString(v.Model) || strings.Contains(v.Model, "://") || n == "opcnode" && (!strings.Contains(v.Model, "/") || strings.HasSuffix(v.Model, "/") || strings.Contains(v.Model, " ")) {
			return errors.New("模型格式无效，OpenCode 请填写 provider/model")
		}
	default:
		return errors.New("未知模型模式")
	}
	if v.Proxy != "custom" && v.URL != "" {
		return errors.New("仅自定义代理可填写地址")
	}
	switch v.Proxy {
	case "", "inherit", "direct", "shared":
	case "custom":
		u, err := url.Parse(v.URL)
		if err != nil || !config.ValidLLMProxyTypes[u.Scheme] || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return errors.New("代理须为 http、https 或 socks5 地址，不能包含凭据、路径或参数")
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return errors.New("请填写有效的代理端口")
		}
	default:
		return errors.New("未知代理模式")
	}
	return nil
}
func SaveRuntime(c *config.Config, n string, v Runtime) error {
	if err := v.validate(n); err != nil {
		return err
	}
	if _, err := v.environment(c); err != nil {
		return err
	}
	if c.DataDir == "" {
		return errors.New("未配置数据目录")
	}
	return cliproc.WriteJSON(runtimePath(c, n), v)
}
func (v Runtime) environment(c *config.Config) ([]string, error) {
	if v.Proxy == "" || v.Proxy == "inherit" {
		return os.Environ(), nil
	}
	address := v.URL
	if v.Proxy == "shared" {
		u, err := config.BuildLLMProxyURL(true, c.LLMProxyType, c.LLMProxyHost, c.LLMProxyPort, c.LLMProxyUsername, c.LLMProxyPassword)
		if err != nil {
			return nil, errors.New("请先在系统设置中配置小满代理地址和端口")
		}
		address = u.String()
	}
	bypass := []string{"localhost", "127.0.0.1", "::1"}
	if u, err := url.Parse(c.HookURL); err == nil && u.Hostname() != "" {
		bypass = append(bypass, u.Hostname())
	}
	var env []string
	for _, s := range os.Environ() {
		k, val, _ := strings.Cut(s, "=")
		switch strings.ToLower(k) {
		case "http_proxy", "https_proxy", "all_proxy":
			continue
		case "no_proxy":
			if val != "" {
				bypass = append(bypass, val)
			}
			continue
		}
		env = append(env, s)
	}
	for _, k := range []string{"http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
		value := address
		if k == "no_proxy" {
			value = strings.Join(bypass, ",")
		} else if v.Proxy == "direct" {
			continue
		}
		env = append(env, k+"="+value, strings.ToUpper(k)+"="+value)
	}
	return env, nil
}
func (v Runtime) executable(n string) string {
	if v.Binary != "" {
		return v.Binary
	}
	if n == "opcnode" && os.Getenv("OPENCODE_BIN") != "" {
		return os.Getenv("OPENCODE_BIN")
	}
	return commands[n]
}
func (v Runtime) choose(requested, fallback string) string {
	if m := strings.TrimSpace(requested); m != "" {
		return m
	}
	if v.Mode == "native" {
		return ""
	}
	if v.Mode == "fixed" {
		return v.Model
	}
	return fallback
}
func (v Runtime) apply(n string, argv []string, model string) []string {
	wrapped := config.IsACPAgent(n) || n == "antigravity"
	if v.Binary != "" {
		if wrapped {
			argv = append(argv, "--command", v.Binary)
		} else {
			argv[0] = v.Binary
		}
	}
	if config.IsACPAgent(n) && v.Mode == "fixed" && model != "" {
		argv = append(argv, "--require-model")
	}
	if n == "omp" && v.Mode == "native" && model == "" {
		argv = append(argv, "--native-model")
	}
	if model == "" {
		return argv
	}
	if n == "pi" {
		return piModelEchoArgv(argv, model)
	}
	if n == "codex" {
		return append([]string{argv[0], "--model", model}, argv[1:]...)
	}
	return append(argv, "--model", model)
}
