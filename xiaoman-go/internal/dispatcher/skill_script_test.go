package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
)

func newSkillScriptDispatcher(t *testing.T) (*Dispatcher, string) {
	t.Helper()
	baseDir := t.TempDir()
	skillsDir := filepath.Join(baseDir, "skills")
	scriptDir := filepath.Join(skillsDir, "demo-skill", "scripts")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(scriptDir, "hello.sh")
	scriptBody := "#!/usr/bin/env bash\necho \"arg=$1 skill=$XIAOMAN_SKILL_NAME\"\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Load()
	cfg.BaseDir = baseDir
	cfg.DataDir = baseDir
	cfg.CustomSkillsDir = skillsDir
	return &Dispatcher{cfg: cfg}, baseDir
}

func TestRunSkillScript(t *testing.T) {
	d, _ := newSkillScriptDispatcher(t)

	// 1. 正常执行 .sh 脚本并验证传参与环境变量
	out := d.RunSkillScript(context.Background(), "demo-skill", "scripts/hello.sh", []string{"world"}, 10, nil)
	if !strings.Contains(out, "脚本执行成功") || !strings.Contains(out, "arg=world skill=demo-skill") {
		t.Fatalf("unexpected output: %q", out)
	}

	// 2. 路径穿越拦截
	escapeOut := d.RunSkillScript(context.Background(), "demo-skill", "../../etc/passwd", nil, 5, nil)
	if !strings.Contains(escapeOut, "越界") && !strings.Contains(escapeOut, "不存在") {
		t.Fatalf("expected traversal rejection, got: %q", escapeOut)
	}

	// 3. 非法 skill 名拦截
	badSkill := d.RunSkillScript(context.Background(), "../bad", "scripts/hello.sh", nil, 5, nil)
	if !strings.Contains(badSkill, "不合法") {
		t.Fatalf("expected invalid skill name, got: %q", badSkill)
	}

	// 4. 非法 script（绝对路径）拦截
	absScript := d.RunSkillScript(context.Background(), "demo-skill", "/etc/passwd", nil, 5, nil)
	if !strings.Contains(absScript, "相对路径") {
		t.Fatalf("expected absolute script rejection, got: %q", absScript)
	}
}

func TestRunSkillScriptUnsetEnv(t *testing.T) {
	d, baseDir := newSkillScriptDispatcher(t)

	scriptDir := filepath.Join(baseDir, "skills", "demo-skill", "scripts")
	envScript := filepath.Join(scriptDir, "env.sh")
	body := "#!/usr/bin/env bash\n" +
		"echo \"token=${HONGLING_TOKEN:-<unset>}\"\n" +
		"echo \"key=${HONGLING_API_KEY:-<unset>}\"\n" +
		"echo \"keep=${XIAOMAN_TEST_KEEP:-<unset>}\"\n"
	if err := os.WriteFile(envScript, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HONGLING_TOKEN", "expired-token")
	t.Setenv("HONGLING_API_KEY", "valid-key")
	t.Setenv("XIAOMAN_TEST_KEEP", "kept")

	// 1. 不传 unset_env：完全继承
	inherited := d.RunSkillScript(context.Background(), "demo-skill", "scripts/env.sh", nil, 10, nil)
	if !strings.Contains(inherited, "token=expired-token") ||
		!strings.Contains(inherited, "key=valid-key") ||
		!strings.Contains(inherited, "keep=kept") {
		t.Fatalf("expected full inheritance, got: %q", inherited)
	}

	// 2. 传 unset_env：被剔除变量在子进程中不可见，其余保留
	out := d.RunSkillScript(context.Background(), "demo-skill", "scripts/env.sh", nil, 10,
		[]string{"HONGLING_TOKEN", "  HONGLING_API_KEY  ", "", "NOT_EXIST_VAR"})
	if !strings.Contains(out, "脚本执行成功") {
		t.Fatalf("expected success, got: %q", out)
	}
	if !strings.Contains(out, "token=<unset>") || !strings.Contains(out, "key=<unset>") {
		t.Fatalf("expected unset vars removed, got: %q", out)
	}
	if strings.Contains(out, "expired-token") || strings.Contains(out, "valid-key") {
		t.Fatalf("unset vars leaked into child env: %q", out)
	}
	if !strings.Contains(out, "keep=kept") {
		t.Fatalf("unrelated env var should be inherited, got: %q", out)
	}

	// 3. 空数组等价于不传
	empty := d.RunSkillScript(context.Background(), "demo-skill", "scripts/env.sh", nil, 10, []string{})
	if !strings.Contains(empty, "token=expired-token") {
		t.Fatalf("empty unset_env should keep inheritance, got: %q", empty)
	}
}

func TestBuildSkillScriptEnv(t *testing.T) {
	inherited := []string{"A=1", "B=2", "C=3", "MALFORMED"}
	env := buildSkillScriptEnv(inherited, []string{"B", " ", "D"}, "XIAOMAN_SKILL_NAME=demo")

	want := []string{"A=1", "C=3", "MALFORMED", "XIAOMAN_SKILL_NAME=demo"}
	if len(env) != len(want) {
		t.Fatalf("unexpected env: %#v", env)
	}
	for i := range want {
		if env[i] != want[i] {
			t.Fatalf("env[%d]=%q, want %q (all: %#v)", i, env[i], want[i], env)
		}
	}
}