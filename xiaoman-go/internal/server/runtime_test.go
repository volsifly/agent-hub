package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"xiaoman/internal/config"
)

func TestAdminAgentRuntime(t *testing.T) {
	t.Setenv("AGENT_HUB_ADMIN_TOKEN", "test-only")
	s := &Server{cfg: &config.Config{DataDir: t.TempDir(), CodexMode: "appserver"}}
	h := s.adminHandler()
	for _, tc := range []struct {
		n, token, body string
		code           int
	}{
		{"opcnode", "", "{}", 401}, {"opcnode", "test-only", `{"proxy":"invalid"}`, 400},
		{"codex", "test-only", "{}", 409}, {"unknown", "test-only", "{}", 404},
		{"opcnode", "test-only", `{"proxy":"direct","mode":"fixed","model":"example/flash"}`, 200},
	} {
		req := httptest.NewRequest("PUT", "/admin/api/agents/"+tc.n+"/runtime", strings.NewReader(tc.body))
		req.Header.Set("X-Admin-Token", tc.token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	req := httptest.NewRequest("GET", "/admin/api/agents", nil)
	req.Header.Set("X-Admin-Token", "test-only")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "example/flash") {
		t.Fatal("missing saved model")
	}
}
