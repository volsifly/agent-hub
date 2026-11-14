// mockagent.go 本地 mock agent 子命令。
//
// 这是 MOCK_AGENT=1 时的零成本联调 agent：解析 --session-id / --resume，
// 读取 stdin 里的任务说明，输出固定会话 id 与执行日志；新建会话时还会在工作
// 目录写入 mock_output.txt，用于验证“任务说明自包含 + 文件产出回流”的最小链路。
package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// mockAgentMain 兼容旧 mock 脚本的 CLI 契约：
//
//	xiaoman mock-agent --session-id <id>   # 新建（或指定 session）
//	xiaoman mock-agent --resume <id>       # 复用既有 session
func mockAgentMain(argv []string) int {
	resume := false
	sessionID := ""
	for i := 0; i < len(argv); i++ {
		switch argv[i] {
		case "--resume":
			if i+1 < len(argv) {
				i++
				sessionID = strings.TrimSpace(argv[i])
			}
			resume = true
		case "--session-id":
			if i+1 < len(argv) {
				i++
				sessionID = strings.TrimSpace(argv[i])
			}
		}
	}
	if sessionID == "" {
		sessionID = randomUUID()
	}

	task, _ := io.ReadAll(os.Stdin)
	task = []byte(strings.TrimSpace(string(task)))
	if len(task) > 200 {
		task = task[:200]
	}
	cwd, _ := os.Getwd()

	if resume {
		fmt.Printf("[mock] resume session: %s\n", sessionID)
	}
	fmt.Printf("session_id=%s\n", sessionID)
	fmt.Printf("[mock] agent 启动，工作目录: %s\n", cwd)
	fmt.Printf("[mock] 收到任务: %s\n", string(task))
	if !resume {
		if err := os.WriteFile(filepath.Join(cwd, "mock_output.txt"),
			[]byte("mock 产出文件\n"), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "[mock] 写入 mock_output.txt 失败: %v\n", err)
			return 1
		}
		fmt.Println("[mock] 执行完成，已生成 mock_output.txt")
	}
	return 0
}

// randomUUID 生成 uuid4 形态字符串（无需第三方依赖）。
func randomUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败极罕见；退化为时间纳秒兜底，保证 mock agent 仍可用。
		return fmt.Sprintf("mock-%016x", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[0:4]) + "-" +
		hex.EncodeToString(b[4:6]) + "-" +
		hex.EncodeToString(b[6:8]) + "-" +
		hex.EncodeToString(b[8:10]) + "-" +
		hex.EncodeToString(b[10:16])
}
