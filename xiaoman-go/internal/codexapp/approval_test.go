package codexapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPolicyWhitelistDefault(t *testing.T) {
	p := &Policy{Mode: "whitelist"}
	allow := []string{
		"ls -la", "cat README.md", "head -20 main.go", "grep -rn TODO .",
		"git status", "git log --oneline -5", "git diff HEAD~1", "git show abc",
		"go test ./...", "go build ./...", "go version", "node --version",
		"/usr/bin/ls -l", "sudo ls /etc", "python3 --version", "npm ls",
	}
	for _, cmd := range allow {
		if ok, why := p.DecideCommand(cmd); !ok {
			t.Errorf("期望放行 %q，实际拒绝：%s", cmd, why)
		}
	}
	deny := []string{
		"rm -rf /tmp/x", "git push origin main", "git commit -m x",
		"curl https://evil.example", "wget http://x", "node evil.js",
		"python3 -c 'import os; os.system(1)'", "systemctl restart nginx",
		"chmod 777 /etc/passwd", "sed -i s/a/b/ /etc/hosts", "dd if=/dev/zero of=/dev/sda",
		"make install", "pip install requests", "docker run -it ubuntu",
	}
	for _, cmd := range deny {
		if ok, _ := p.DecideCommand(cmd); ok {
			t.Errorf("期望拒绝 %q，实际放行", cmd)
		}
	}
}

func TestPolicyAllowAllAndDenyAll(t *testing.T) {
	allowAll := &Policy{Mode: "allow_all"}
	if ok, _ := allowAll.DecideCommand("rm -rf /"); !ok {
		t.Error("allow_all 应放行任意命令")
	}
	denyAll := &Policy{Mode: "deny_all"}
	if ok, _ := denyAll.DecideCommand("ls"); ok {
		t.Error("deny_all 应拒绝一切命令")
	}
}

func TestPolicyExtraWhitelist(t *testing.T) {
	p := &Policy{Mode: "whitelist", Whitelist: []string{"make", "terraform plan"}}
	if ok, _ := p.DecideCommand("make build"); !ok {
		t.Error("额外白名单 make 应放行")
	}
	if ok, _ := p.DecideCommand("terraform plan -out x"); !ok {
		t.Error("额外白名单 terraform plan 前缀应放行")
	}
	if ok, _ := p.DecideCommand("terraform destroy"); ok {
		t.Error("terraform destroy 不应放行")
	}
	if ok, _ := p.DecideCommand("rm -rf /"); ok {
		t.Error("额外白名单不应影响其他拒绝判断")
	}
}

func TestPolicyEmptyCommand(t *testing.T) {
	p := &Policy{Mode: "whitelist"}
	if ok, _ := p.DecideCommand("   "); ok {
		t.Error("空命令应拒绝")
	}
}

// TestApprovalLogBoundToRunUnderConcurrency 覆盖「并发错记」场景：
// 两个 run 同时活动，审批请求并发到达时，日志必须按请求参数里的 threadId
// 定向写到各自的 run，绝不能串到别的 run（旧实现任取一个活动 run 会记错）。
func TestApprovalLogBoundToRunUnderConcurrency(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(newTestConfig(t, ""))

	logA, err := os.Create(filepath.Join(dir, "runA.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logA.Close()
	logB, err := os.Create(filepath.Join(dir, "runB.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logB.Close()

	newHandle := func(runID int64) *runHandle {
		return &runHandle{
			job:   Job{RunID: runID},
			done:  make(chan struct{}),
			notif: make(chan *Message, 4),
		}
	}
	hA := newHandle(1)
	hB := newHandle(2)
	mgr.registerRun(hA)
	mgr.registerRun(hB)
	mgr.setRunThread(hA, "thread-A")
	mgr.setRunThread(hB, "thread-B")
	mgr.setRunLog(hA, logA)
	mgr.setRunLog(hB, logB)
	defer mgr.unregisterRun(hA)
	defer mgr.unregisterRun(hB)

	// 并发触发审批请求，命令各带唯一标记；thread 标识来自本次请求参数。
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = mgr.HandleServerRequest(context.Background(), "execCommandApproval",
				[]byte(`{"threadId":"thread-A","command":["ls","MARKER_A"]}`))
		}()
		go func() {
			defer wg.Done()
			_, _ = mgr.HandleServerRequest(context.Background(), "execCommandApproval",
				[]byte(`{"threadId":"thread-B","command":["cat","MARKER_B"]}`))
		}()
	}
	wg.Wait()
	_ = logA.Sync()
	_ = logB.Sync()

	bA, _ := os.ReadFile(filepath.Join(dir, "runA.log"))
	bB, _ := os.ReadFile(filepath.Join(dir, "runB.log"))
	if strings.Contains(string(bA), "MARKER_B") {
		t.Error("run A 日志串入了 run B 的审批记录（并发错记）")
	}
	if strings.Contains(string(bB), "MARKER_A") {
		t.Error("run B 日志串入了 run A 的审批记录（并发错记）")
	}
	if !strings.Contains(string(bA), "MARKER_A") {
		t.Error("run A 日志缺少自己的审批记录（thread 绑定未生效）")
	}
	if !strings.Contains(string(bB), "MARKER_B") {
		t.Error("run B 日志缺少自己的审批记录（thread 绑定未生效）")
	}
}
