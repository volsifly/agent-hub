package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"xiaoman/internal/cliagent"
)

func (s *Server) adminRuntime(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("name")
	if s.cfg.AgentSpecs()[n] == nil || n == "mock" {
		errJSON(w, 404, "未知 Agent")
		return
	}
	if n == "codex" && s.cfg.CodexMode == "appserver" {
		errJSON(w, 409, "共享 Codex 服务由外部进程管理")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		errJSON(w, 400, "需要同源 JSON 请求")
		return
	}
	if r.Method == "PUT" {
		var v cliagent.Runtime
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			errJSON(w, 400, "运行配置格式错误")
			return
		}
		if err := cliagent.SaveRuntime(s.cfg, n, v); err != nil {
			errJSON(w, 400, err.Error())
			return
		}
		writeJSON(w, 200, cliagent.RuntimeInfo(s.cfg, n))
		return
	}
	action := r.PathValue("action")
	if action != "models" && action != "test" {
		errJSON(w, 404, "未知检测操作")
		return
	}
	result, err := cliagent.Probe(r.Context(), s.cfg, n, action == "models")
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, result)
}
