// pipeline_test.go：@ 前缀直连路由对 omp 与 @acp（默认 ACP agent 开关）的解析。
package pipeline

import (
	"testing"

	"xiaoman/internal/config"
)

func TestResolvePrefixAgent(t *testing.T) {
	cases := []struct {
		name, defAgent, want string
	}{
		{"omp", "omp", "omp"},
		{"opencode", "omp", "opcnode"}, // 静态别名
		{"acp", "omp", "omp"},          // @acp → 默认 ACP agent=omp
		{"acp", "opencode", "opcnode"}, // 开关切到 opencode 后 @acp → opcnode
		{"codex", "omp", "codex"},
	}
	for _, c := range cases {
		p := &Pipeline{cfg: &config.Config{ACPDefaultAgent: c.defAgent}}
		if got := p.resolvePrefixAgent(c.name); got != c.want {
			t.Errorf("resolvePrefixAgent(%q) default=%q = %q，期望 %q",
				c.name, c.defAgent, got, c.want)
		}
	}
}

func TestPrefixReMatchesOmpAndAcp(t *testing.T) {
	for _, name := range []string{"omp", "acp", "opcnode", "opencode"} {
		m := prefixRe.FindStringSubmatch("@" + name + " 做个任务")
		if m == nil || m[1] != name {
			t.Errorf("@%s 未被 prefixRe 识别: %v", name, m)
		}
	}
}
