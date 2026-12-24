package cliagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"xiaoman/internal/config"
)

func TestRuntimeOverride(t *testing.T) {
	c := &config.Config{DataDir: t.TempDir(), OpenCodeModel: "env/old", LLMProxyHost: "localhost", LLMProxyPort: 8888, LLMProxyPassword: "example-only", HookURL: "http://internal.example/hook"}
	t.Setenv("HTTPS_PROXY", "http://old:1234")
	t.Setenv("no_proxy", "internal.net")
	v := Runtime{Mode: "fixed", Model: "example/flash", Proxy: "shared"}
	if err := SaveRuntime(c, "opcnode", v); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRuntime(c, "opcnode")
	if err != nil || got != v {
		t.Fatal(got, err)
	}
	other, err := LoadRuntime(c, "pi")
	if err != nil || other != (Runtime{}) {
		t.Fatal("cross-agent override")
	}
	if v.choose("task/model", "old") != "task/model" || v.choose("", "old") != v.Model {
		t.Fatal("priority")
	}
	env, _ := v.environment(c)
	if !slices.Contains(env, "https_proxy=http://:example-only@localhost:8888") || slices.Contains(env, "HTTPS_PROXY=http://old:1234") || !strings.Contains(strings.Join(env, " "), "internal.example") {
		t.Fatal("shared proxy")
	}
	b, _ := json.Marshal(RuntimeInfo(c, "opcnode"))
	if strings.Contains(string(b), "example-only") {
		t.Fatal("credential in admin response")
	}
	direct := Runtime{Proxy: "direct", Mode: "native"}
	env, _ = direct.environment(c)
	if slices.Contains(env, "HTTPS_PROXY=http://old:1234") || direct.choose("", "old") != "" {
		t.Fatal("direct/native")
	}
	if !slices.Contains(direct.apply("omp", []string{"xiaoman", "acp"}, ""), "--native-model") {
		t.Fatal("omp fallback")
	}
	for _, bad := range []Runtime{{Proxy: "custom", URL: "http://secret@host:80"}, {Proxy: "custom", URL: "https://host:99999"}, {Binary: "/bin/sh"}, {Mode: "fixed", Model: "oops"}, {Proxy: "unknown"}} {
		if SaveRuntime(c, "opcnode", bad) == nil {
			t.Fatal("accepted invalid input")
		}
	}
	if err := SaveRuntime(c, "opcnode", Runtime{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadRuntime(c, "opcnode"); got.choose("", c.OpenCodeModel) != "env/old" {
		t.Fatal("restore")
	}
}

func TestRuntimeProbe(t *testing.T) {
	root := t.TempDir()
	c := &config.Config{DataDir: root}
	bin := filepath.Join(root, "codebuddy")
	v := Runtime{Binary: bin, Proxy: "custom", URL: "http://localhost:7890", Mode: "fixed", Model: "sample"}
	for _, tc := range []struct {
		out  string
		ok   bool
		want string
	}{
		{"OK", true, ""}, {"429 Too Many Requests", false, "受限"}, {"403 not available in your country", false, "地区"}, {"random", false, "未收到"},
	} {
		script := "#!/bin/sh\n[ \"$HTTPS_PROXY\" = http://localhost:7890 ] && [ \"$http_proxy\" = \"$HTTPS_PROXY\" ] || exit 9\ncase \"$*\" in *'--model sample'*) ;; *) exit 10;; esac\necho '" + tc.out + "'\n"
		if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if err := SaveRuntime(c, "codebuddy", v); err != nil {
			t.Fatal(err)
		}
		result, err := Probe(t.Context(), c, "codebuddy", false)
		if err != nil || result["ok"] != tc.ok || !strings.Contains(result["reason"].(string), tc.want) {
			t.Fatal(result, err)
		}
	}
}
func TestOpenCodeRuntime(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("OPENCODE_CONFIG", "")
	dir := filepath.Join(root, "opencode")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for f, b := range map[string]string{"opencode.json": `{"model":"x/configured"}`, "model.json": `{"recent":[{"providerID":"x","modelID":"recent"}]}`, "opencode": "#!/bin/sh\n[ \"$1\" = models ] && printf 'x/flash\\nx/flash\\nx/other\\n'\n"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(b), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := &config.Config{DataDir: root}
	v := Runtime{Binary: filepath.Join(dir, "opencode"), Mode: "fixed", Model: "x/flash"}
	if err := SaveRuntime(c, "opcnode", v); err != nil {
		t.Fatal(err)
	}
	info := RuntimeInfo(c, "opcnode")
	if info["recent"] != "x/recent" || info["native"] != "x/configured" {
		t.Fatal(info)
	}
	result, err := Probe(t.Context(), c, "opcnode", true)
	if err != nil || !slices.Equal(result["models"].([]string), []string{"x/flash", "x/other"}) {
		t.Fatal(result, err)
	}
	e := &Engine{cfg: c}
	args := e.runtimeArgv(v, c.AgentSpecs()["opcnode"], "opcnode", root, "existing", true, v.Model)
	if !strings.Contains(strings.Join(args, " "), "--resume existing --command "+v.Binary+" --require-model --model x/flash") {
		t.Fatal(args)
	}
}
