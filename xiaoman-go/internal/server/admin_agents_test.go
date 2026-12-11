package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/settings"
)

func TestAdminAgentsInfoGetAndUpdate(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Load()
	cfg.DataDir = tmp
	cfg.AgentInfoOverride = map[string]string{}
	cfg.AgentEnabledOverride = map[string]bool{}
	settings.Bind(cfg)

	srv := &Server{cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/agents", srv.adminAgents)
	mux.HandleFunc("PUT /admin/api/agents/{name}", srv.adminAgentUpdate)

	// 1. 默认返回 AgentSpec.Description
	req := httptest.NewRequest(http.MethodGet, "/admin/api/agents", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/agents status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Agents []struct {
			Name        string `json:"name"`
			Info        string `json:"info"`
			DefaultInfo string `json:"default_info"`
			Enabled     bool   `json:"enabled"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal listResp: %v", err)
	}
	var foundCodex bool
	for _, a := range listResp.Agents {
		if a.Name == "codex" {
			foundCodex = true
			if a.Info == "" || a.Info != a.DefaultInfo {
				t.Fatalf("codex default info mismatch: info=%q default_info=%q", a.Info, a.DefaultInfo)
			}
		}
	}
	if !foundCodex {
		t.Fatalf("codex not found in GET /admin/api/agents")
	}

	// 2. 仅更新 info，不影响 enabled
	customInfo := "擅长后端 Go 重构与单测验证；用户偏好复杂任务优先使用。"
	body, _ := json.Marshal(map[string]any{"info": customInfo})
	req = httptest.NewRequest(http.MethodPut, "/admin/api/agents/codex", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/api/agents/codex status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := cfg.AgentInfo("codex"); got != customInfo {
		t.Fatalf("cfg.AgentInfo(codex) = %q, want %q", got, customInfo)
	}

	// 3. 重新加载 settings.json，验证持久化生效
	cfg.AgentInfoOverride = map[string]string{}
	settings.Load()
	if got := cfg.AgentInfo("codex"); got != customInfo {
		t.Fatalf("after reload cfg.AgentInfo(codex) = %q, want %q", got, customInfo)
	}

	// 4. 空负载返回 400
	req = httptest.NewRequest(http.MethodPut, "/admin/api/agents/codex", bytes.NewReader([]byte(`{}`)))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty PUT status=%d, want 400", rec.Code)
	}
}
