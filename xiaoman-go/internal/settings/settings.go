// Package settings 运行时可变设置（对应 app/settings.py）：
// data/settings.json 持久化，保存后即时覆盖 config 值。
//
// 优先级：settings.json > .env > 代码默认值。settings.json 只存显式保存过的字段。
// 敏感字段（api_key / app_secret）在文件里明文落盘（权限 0600），但 API 层永不回传明文：
// 读取接口把敏感字段置 nil 并附 `<field>_set` 布尔；保存时敏感字段留空 = 保持原值。
package settings

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"xiaoman/internal/config"
)

// SecretKeys 敏感字段：读取时掩码，保存时留空表示保持原值。
var SecretKeys = map[string]bool{
	"llm.api_key": true, "llm.proxy_password": true, "dingtalk.app_secret": true, "vision.api_key": true,
}

var llmProviders = map[string]bool{"openai_compatible": true, "deepseek": true, "dashscope": true}
var llmProxyTypes = map[string]bool{"http": true, "https": true, "socks5": true}

// Field 字段注册表：(json_key, config 属性名, 类型, 校验函数)。
type Field struct {
	Key    string
	Attr   string
	Type   string // string | int | float | bool
	Checks []func(v any) string
}

func httpURLValidator(label string) func(v any) string {
	return func(v any) string {
		s, _ := v.(string)
		if s == "" {
			return ""
		}
		if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
			return label + " 须以 http:// 或 https:// 开头"
		}
		if _, err := url.Parse(s); err != nil {
			return label + " 不是合法 URL"
		}
		return ""
	}
}

func rangeCheck(field string, lo, hi float64) func(v any) string {
	return func(v any) string {
		switch t := v.(type) {
		case int:
			if float64(t) < lo || float64(t) > hi {
				return fmt.Sprintf("%s 须在 %g ~ %g", field, lo, hi)
			}
		case float64:
			if t < lo || t > hi {
				return fmt.Sprintf("%s 须在 %g ~ %g", field, lo, hi)
			}
		}
		return ""
	}
}

func positiveCheck(field, msg string) func(v any) string {
	return func(v any) string {
		switch t := v.(type) {
		case int:
			if t < 1 {
				return msg
			}
		case float64:
			if t < 1 {
				return msg
			}
		}
		return ""
	}
}

func nonNegativeCheck(field, msg string) func(v any) string {
	return func(v any) string {
		switch t := v.(type) {
		case int:
			if t < 0 {
				return msg
			}
		case float64:
			if t < 0 {
				return msg
			}
		}
		return ""
	}
}

// Fields 字段注册表（与 Python 版 FIELDS 对齐）。
var Fields = []Field{
	{"llm.provider", "LLMProvider", "string", []func(v any) string{func(v any) string {
		s, _ := v.(string)
		if !llmProviders[s] {
			return "provider 须为 openai_compatible / deepseek / dashscope"
		}
		return ""
	}}},
	{"llm.model", "LLMModel", "string", nil},
	{"llm.api_key", "LLMAPIKey", "string", nil},
	{"llm.base_url", "LLMBaseURL", "string", []func(v any) string{httpURLValidator("base_url")}},
	{"llm.temperature", "LLMTemperature", "float", []func(v any) string{rangeCheck("temperature", 0, 2)}},
	{"llm.proxy_enabled", "LLMProxyEnabled", "bool", nil},
	{"llm.proxy_type", "LLMProxyType", "string", []func(v any) string{func(v any) string {
		s := strings.ToLower(strings.TrimSpace(fmt.Sprint(v)))
		if s == "" {
			return ""
		}
		if !llmProxyTypes[s] {
			return "代理协议须为 http / https / socks5"
		}
		return ""
	}}},
	{"llm.proxy_host", "LLMProxyHost", "string", nil},
	{"llm.proxy_port", "LLMProxyPort", "int", []func(v any) string{rangeCheck("代理端口", 0, 65535)}},
	{"llm.proxy_username", "LLMProxyUsername", "string", nil},
	{"llm.proxy_password", "LLMProxyPassword", "string", nil},
	{"dingtalk.enabled", "DingtalkEnabled", "bool", nil},
	{"dingtalk.app_key", "DingtalkAppKey", "string", nil},
	{"dingtalk.app_secret", "DingtalkAppSecret", "string", nil},
	{"dingtalk.robot_code", "DingtalkRobotCode", "string", nil},
	{"chat_vision.enabled", "ChatVisionEnabled", "bool", nil},
	{"chat_vision.max_images", "ChatVisionMaxImages", "int", []func(v any) string{rangeCheck("max_images", 1, 10)}},
	{"chat_vision.max_image_mb", "ChatVisionMaxImageMB", "float", []func(v any) string{rangeCheck("max_image_mb", 0.1, 50)}},
	{"chat_vision.timeout_seconds", "ChatVisionTimeoutSeconds", "float", []func(v any) string{rangeCheck("timeout", 1, 600)}},
	{"vision.enabled", "VisionEnabled", "bool", nil},
	{"vision.model", "VisionModel", "string", nil},
	{"vision.api_key", "VisionAPIKey", "string", nil},
	{"vision.base_url", "VisionBaseURL", "string", []func(v any) string{httpURLValidator("vision base_url")}},
	{"vision.max_image_mb", "VisionMaxImageMB", "float", []func(v any) string{rangeCheck("max_image_mb", 0.1, 50)}},
	{"vision.timeout_seconds", "VisionTimeoutSeconds", "float", []func(v any) string{rangeCheck("timeout", 1, 600)}},
	{"behavior.cli_timeout_seconds", "CLITimeoutSeconds", "int", []func(v any) string{positiveCheck("超时", "超时须为正整数秒")}},
	{"behavior.context_message_limit", "ContextMessageLimit", "int", []func(v any) string{positiveCheck("上下文条数", "上下文条数须为正整数")}},
	{"behavior.history_injection_enabled", "HistoryInjectionEnabled", "bool", nil},
	{"behavior.history_injection_max_messages", "HistoryInjectionMaxMessages", "int", []func(v any) string{rangeCheck("注入条数", 1, 200)}},
	{"behavior.history_auto_context_enabled", "HistoryAutoContextEnabled", "bool", nil},
	{"behavior.history_auto_context_max_messages", "HistoryAutoContextMaxMessages", "int", []func(v any) string{rangeCheck("跨轮记忆条数", 1, 200)}},
	{"behavior.agent_profile_survey_hours", "AgentProfileSurveyHours", "float", []func(v any) string{
		func(v any) string {
			switch t := v.(type) {
			case float64:
				if t < 0.5 {
					return "摸底间隔须 ≥ 0.5 小时"
				}
			case int:
				if float64(t) < 0.5 {
					return "摸底间隔须 ≥ 0.5 小时"
				}
			}
			return ""
		}}},
	{"behavior.session_reuse_days", "CLISessionReuseDays", "float", []func(v any) string{
		nonNegativeCheck("session 复用天数", "session 复用天数须 ≥ 0（0 表示永不按过期丢弃）")}},
}

var fieldsByKey = func() map[string]*Field {
	m := map[string]*Field{}
	for i := range Fields {
		m[Fields[i].Key] = &Fields[i]
	}
	return m
}()

// getter / setter：把 config 字段映射为 any。
func getConfigValue(cfg *config.Config, attr string) any {
	switch attr {
	case "LLMProvider":
		return cfg.LLMProvider
	case "LLMModel":
		return cfg.LLMModel
	case "LLMAPIKey":
		return cfg.LLMAPIKey
	case "LLMBaseURL":
		return cfg.LLMBaseURL
	case "LLMTemperature":
		if cfg.LLMTemperature == nil {
			return nil
		}
		return *cfg.LLMTemperature
	case "LLMProxyEnabled":
		return cfg.LLMProxyEnabled
	case "LLMProxyType":
		return cfg.LLMProxyType
	case "LLMProxyHost":
		return cfg.LLMProxyHost
	case "LLMProxyPort":
		return cfg.LLMProxyPort
	case "LLMProxyUsername":
		return cfg.LLMProxyUsername
	case "LLMProxyPassword":
		return cfg.LLMProxyPassword
	case "DingtalkEnabled":
		return cfg.DingtalkEnabled
	case "DingtalkAppKey":
		return cfg.DingtalkAppKey
	case "DingtalkAppSecret":
		return cfg.DingtalkAppSecret
	case "DingtalkRobotCode":
		return cfg.DingtalkRobotCode
	case "ChatVisionEnabled":
		return cfg.ChatVisionEnabled
	case "ChatVisionMaxImages":
		return cfg.ChatVisionMaxImages
	case "ChatVisionMaxImageMB":
		return cfg.ChatVisionMaxImageMB
	case "ChatVisionTimeoutSeconds":
		return cfg.ChatVisionTimeoutSeconds
	case "VisionEnabled":
		return cfg.VisionEnabled
	case "VisionModel":
		return cfg.VisionModel
	case "VisionAPIKey":
		return cfg.VisionAPIKey
	case "VisionBaseURL":
		return cfg.VisionBaseURL
	case "VisionMaxImageMB":
		return cfg.VisionMaxImageMB
	case "VisionTimeoutSeconds":
		return cfg.VisionTimeoutSeconds
	case "CLITimeoutSeconds":
		return cfg.CLITimeoutSeconds
	case "ContextMessageLimit":
		return cfg.ContextMessageLimit
	case "HistoryInjectionEnabled":
		return cfg.HistoryInjectionEnabled
	case "HistoryInjectionMaxMessages":
		return cfg.HistoryInjectionMaxMessages
	case "HistoryAutoContextEnabled":
		return cfg.HistoryAutoContextEnabled
	case "HistoryAutoContextMaxMessages":
		return cfg.HistoryAutoContextMaxMessages
	case "AgentProfileSurveyHours":
		return cfg.AgentProfileSurveyHours
	case "CLISessionReuseDays":
		return cfg.CLISessionReuseDays
	}
	return nil
}

func setConfigValue(cfg *config.Config, attr string, v any) {
	switch attr {
	case "LLMProvider":
		cfg.LLMProvider, _ = v.(string)
	case "LLMModel":
		cfg.LLMModel, _ = v.(string)
	case "LLMAPIKey":
		cfg.LLMAPIKey, _ = v.(string)
	case "LLMBaseURL":
		cfg.LLMBaseURL, _ = v.(string)
	case "LLMTemperature":
		if f, ok := toFloat(v); ok {
			t := float32(f)
			cfg.LLMTemperature = &t
		}
	case "LLMProxyEnabled":
		cfg.LLMProxyEnabled, _ = v.(bool)
	case "LLMProxyType":
		if s, ok := v.(string); ok {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "" {
				s = "http"
			}
			cfg.LLMProxyType = s
		}
	case "LLMProxyHost":
		if s, ok := v.(string); ok {
			cfg.LLMProxyHost = strings.TrimSpace(s)
		}
	case "LLMProxyPort":
		if n, ok := toInt(v); ok {
			cfg.LLMProxyPort = n
		}
	case "LLMProxyUsername":
		if s, ok := v.(string); ok {
			cfg.LLMProxyUsername = strings.TrimSpace(s)
		}
	case "LLMProxyPassword":
		cfg.LLMProxyPassword, _ = v.(string)
	case "DingtalkEnabled":
		cfg.DingtalkEnabled, _ = v.(bool)
	case "DingtalkAppKey":
		cfg.DingtalkAppKey, _ = v.(string)
	case "DingtalkAppSecret":
		cfg.DingtalkAppSecret, _ = v.(string)
	case "DingtalkRobotCode":
		cfg.DingtalkRobotCode, _ = v.(string)
	case "ChatVisionEnabled":
		cfg.ChatVisionEnabled, _ = v.(bool)
	case "ChatVisionMaxImages":
		if n, ok := toInt(v); ok {
			cfg.ChatVisionMaxImages = n
		}
	case "ChatVisionMaxImageMB":
		if f, ok := toFloat(v); ok {
			cfg.ChatVisionMaxImageMB = f
		}
	case "ChatVisionTimeoutSeconds":
		if f, ok := toFloat(v); ok {
			cfg.ChatVisionTimeoutSeconds = f
		}
	case "VisionEnabled":
		cfg.VisionEnabled, _ = v.(bool)
	case "VisionModel":
		cfg.VisionModel, _ = v.(string)
	case "VisionAPIKey":
		cfg.VisionAPIKey, _ = v.(string)
	case "VisionBaseURL":
		cfg.VisionBaseURL, _ = v.(string)
	case "VisionMaxImageMB":
		if f, ok := toFloat(v); ok {
			cfg.VisionMaxImageMB = f
		}
	case "VisionTimeoutSeconds":
		if f, ok := toFloat(v); ok {
			cfg.VisionTimeoutSeconds = f
		}
	case "CLITimeoutSeconds":
		if n, ok := toInt(v); ok {
			cfg.CLITimeoutSeconds = n
		}
	case "ContextMessageLimit":
		if n, ok := toInt(v); ok {
			cfg.ContextMessageLimit = n
		}
	case "HistoryInjectionEnabled":
		cfg.HistoryInjectionEnabled, _ = v.(bool)
	case "HistoryInjectionMaxMessages":
		if n, ok := toInt(v); ok {
			cfg.HistoryInjectionMaxMessages = n
		}
	case "HistoryAutoContextEnabled":
		cfg.HistoryAutoContextEnabled, _ = v.(bool)
	case "HistoryAutoContextMaxMessages":
		if n, ok := toInt(v); ok {
			cfg.HistoryAutoContextMaxMessages = n
		}
	case "AgentProfileSurveyHours":
		if f, ok := toFloat(v); ok {
			cfg.AgentProfileSurveyHours = f
		}
	case "CLISessionReuseDays":
		if f, ok := toFloat(v); ok {
			cfg.CLISessionReuseDays = f
		}
	}
}

func toInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case float64:
		return int(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err == nil {
			return int(f), true
		}
	}
	return 0, false
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err == nil {
			return f, true
		}
	}
	return 0, false
}

func toBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		return s == "1" || s == "true" || s == "yes" || s == "on"
	case float64:
		return t != 0
	}
	return false
}

// cast 宽松类型转换（bool 接受 true/1/yes；数字允许 "600" / 600.0）。
func cast(value any, typ string) (any, error) {
	switch typ {
	case "bool":
		return toBool(value), nil
	case "int":
		n, ok := toInt(value)
		if !ok {
			return nil, fmt.Errorf("not a number")
		}
		return n, nil
	case "float":
		f, ok := toFloat(value)
		if !ok {
			return nil, fmt.Errorf("not a number")
		}
		return f, nil
	default:
		if value == nil {
			return "", nil
		}
		if s, ok := value.(string); ok {
			return strings.TrimSpace(s), nil
		}
		return fmt.Sprintf("%v", value), nil
	}
}

func validate(key string, value any) string {
	spec := fieldsByKey[key]
	if spec == nil {
		return "未知配置项：" + key
	}
	for _, check := range spec.Checks {
		if msg := check(value); msg != "" {
			return msg
		}
	}
	return ""
}

// flatten {section: {key: value}} → {"section.key": value}（含 channels.dingtalk 归一）。
func flatten(data map[string]any) map[string]any {
	out := map[string]any{}
	for section, kv := range data {
		if section == "channels" {
			continue
		}
		if m, ok := kv.(map[string]any); ok {
			for k, v := range m {
				out[section+"."+k] = v
			}
		}
	}
	if channels, ok := data["channels"].(map[string]any); ok {
		if dt, ok := channels["dingtalk"].(map[string]any); ok {
			for k, v := range dt {
				out["dingtalk."+k] = v
			}
		}
	}
	return out
}

var settingsMu sync.Mutex

func readSettingsFileStrict() (map[string]any, error) {
	path := currentCfg().SettingsPath
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("settings.json 解析失败（已拒绝覆盖以保护现有配置）: %w", err)
	}
	if m == nil {
		return map[string]any{}, nil
	}
	return m, nil
}

func readSettingsFile() map[string]any {
	m, err := readSettingsFileStrict()
	if err != nil {
		log.Printf("[settings] %v", err)
		return map[string]any{}
	}
	return m
}

func writeSettingsFile(data map[string]any) error {
	path := currentCfg().SettingsPath
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(path, 0o600)
}

// savedSecrets 当前已落盘的敏感字段明文（供"留空保持原值"合并用）。
func savedSecrets() map[string]string {
	out := map[string]string{}
	for k, v := range flatten(readSettingsFile()) {
		if SecretKeys[k] {
			if s, ok := v.(string); ok && s != "" {
				out[k] = s
			}
		}
	}
	return out
}

// Load 启动时加载 settings.json 并覆盖 config；文件缺失/损坏时静默用默认值。
// activeCfg 运行期绑定的 Config（main 启动时通过 Bind 注入）。
// Python 版 settings 直接改 config 模块全局；Go 版必须改同一份实例，
// 否则 Load/Save 只作用于临时 Config，配置永远不会生效。
var activeCfg *config.Config

// Bind 绑定运行期 Config（在 Load 之前调用一次）。
func Bind(cfg *config.Config) { activeCfg = cfg }

func currentCfg() *config.Config {
	if activeCfg != nil {
		return activeCfg
	}
	return config.Load()
}

func Load() map[string]any {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	data := readSettingsFile()
	if len(data) == 0 {
		return data
	}
	apply(currentCfg(), flatten(data))
	return data
}

// apply 把合法值写入 config（即时生效）。
func apply(cfg *config.Config, flat map[string]any) {
	for key, raw := range flat {
		if strings.HasPrefix(key, "agents.") {
			name := strings.TrimPrefix(key, "agents.")
			if _, exists := cfg.AgentSpecs()[name]; exists {
				if b, ok := raw.(bool); ok {
					cfg.AgentEnabledOverride[name] = b
				}
			}
			continue
		}
		if strings.HasPrefix(key, "agent_info.") {
			name := strings.TrimPrefix(key, "agent_info.")
			if _, exists := cfg.AgentSpecs()[name]; exists {
				if s, ok := raw.(string); ok {
					if cfg.AgentInfoOverride == nil {
						cfg.AgentInfoOverride = map[string]string{}
					}
					cfg.AgentInfoOverride[name] = s
				}
			}
			continue
		}
		spec := fieldsByKey[key]
		if spec == nil {
			continue
		}
		value, err := cast(raw, spec.Type)
		if err != nil {
			continue
		}
		if msg := validate(key, value); msg != "" {
			continue
		}
		setConfigValue(cfg, spec.Attr, value)
	}
}

// Save 校验 → 合并（敏感字段留空保持原值）→ 落盘 0600 → 覆盖 config。
// 返回错误字典（key -> 文案）；为空表示全部成功。
func Save(payload map[string]any) map[string]string {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	cfg := currentCfg()
	existing, readErr := readSettingsFileStrict()
	if readErr != nil {
		return map[string]string{"_file": readErr.Error()}
	}
	flat := flatten(payload)
	errors := map[string]string{}
	merged := map[string]any{}
	secrets := savedSecrets()
	for key, raw := range flat {
		if strings.HasPrefix(key, "agents.") {
			name := strings.TrimPrefix(key, "agents.")
			b, ok := raw.(bool)
			if _, exists := cfg.AgentSpecs()[name]; !exists || !ok {
				errors[key] = "未知 agent 或开关值不是布尔值"
			} else {
				merged[key] = b
			}
			continue
		}
		if strings.HasPrefix(key, "agent_info.") {
			name := strings.TrimPrefix(key, "agent_info.")
			s, ok := raw.(string)
			if _, exists := cfg.AgentSpecs()[name]; !exists || !ok {
				errors[key] = "未知 agent 或信息不是字符串"
			} else if len([]rune(s)) > 4000 {
				errors[key] = "agent 信息不能超过 4000 字符"
			} else {
				merged[key] = strings.TrimSpace(s)
			}
			continue
		}
		spec := fieldsByKey[key]
		if spec == nil {
			errors[key] = "未知配置项"
			continue
		}
		value, err := cast(raw, spec.Type)
		if err != nil {
			errors[key] = "格式不正确"
			continue
		}
		if SecretKeys[key] {
			if s, _ := value.(string); s == "" {
				continue // 留空 = 保持已保存值，不覆盖
			}
		}
		if msg := validate(key, value); msg != "" {
			errors[key] = msg
			continue
		}
		merged[key] = value
	}
	if len(errors) > 0 {
		return errors
	}
	// 只保存显式改过的字段；未提及的字段保留文件里的旧值
	for key, value := range merged {
		section, k := splitKey(key)
		sec, _ := existing[section].(map[string]any)
		if sec == nil {
			sec = map[string]any{}
			existing[section] = sec
		}
		sec[k] = value
		if section == "dingtalk" {
			ch, _ := existing["channels"].(map[string]any)
			if ch == nil {
				ch = map[string]any{}
				existing["channels"] = ch
			}
			dt, _ := ch["dingtalk"].(map[string]any)
			if dt == nil {
				dt = map[string]any{}
				ch["dingtalk"] = dt
			}
			dt[k] = value
		}
	}
	for key, text := range secrets { // 之前保存过的敏感字段若未出现在本次提交，保持原值
		if _, ok := merged[key]; !ok {
			section, k := splitKey(key)
			sec, _ := existing[section].(map[string]any)
			if sec == nil {
				sec = map[string]any{}
				existing[section] = sec
			}
			if _, exists := sec[k]; !exists {
				sec[k] = text
			}
		}
	}
	if err := writeSettingsFile(existing); err != nil {
		return map[string]string{"_file": "settings.json 写入失败：" + err.Error()}
	}
	apply(cfg, flatten(existing))
	return map[string]string{}
}

func splitKey(key string) (string, string) {
	idx := strings.Index(key, ".")
	if idx < 0 {
		return key, ""
	}
	return key[:idx], key[idx+1:]
}

// PublicView 读取接口出参：普通字段返回当前生效值，敏感字段置 nil 并附 `<key>_set`。
func PublicView() map[string]any {
	cfg := currentCfg()
	saved := flatten(readSettingsFile())
	view := map[string]any{}
	for _, f := range Fields {
		section, k := splitKey(f.Key)
		bucket, _ := view[section].(map[string]any)
		if bucket == nil {
			bucket = map[string]any{}
			view[section] = bucket
		}
		if SecretKeys[f.Key] {
			bucket[k] = nil
			_, savedHas := saved[f.Key]
			cur := getConfigValue(cfg, f.Attr)
			set := savedHas || (cur != nil && cur != "")
			bucket[k+"_set"] = set
		} else {
			bucket[k] = getConfigValue(cfg, f.Attr)
		}
	}
	// Preserve the legacy section for existing clients while exposing the channel view.
	dt, _ := view["dingtalk"].(map[string]any)
	copy := map[string]any{}
	for k, v := range dt {
		copy[k] = v
	}
	view["channels"] = map[string]any{"dingtalk": copy}
	return view
}

// Flatten 暴露给 server 判断钉钉字段是否被改动。
func Flatten(payload map[string]any) map[string]any { return flatten(payload) }

var _ = log.Printf
