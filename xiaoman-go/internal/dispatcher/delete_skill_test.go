package dispatcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
)

func TestDeleteSkill(t *testing.T) {
	skillsDir := t.TempDir()
	cfg := config.Load()
	cfg.CustomSkillsDir = skillsDir
	d := &Dispatcher{cfg: cfg}

	// 准备平铺文件和目录形式的同名 skill
	filePath := filepath.Join(skillsDir, "scheduled-tasks.md")
	dirPath := filepath.Join(skillsDir, "scheduled-tasks")
	if err := os.WriteFile(filePath, []byte("# flat"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "SKILL.md"), []byte("# dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. kind="file" 只删平铺文件，保留目录
	msg := d.DeleteSkill("scheduled-tasks", "file")
	if !strings.Contains(msg, "scheduled-tasks.md") {
		t.Fatalf("unexpected msg: %q", msg)
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("expected flat file to be removed")
	}
	if _, err := os.Stat(dirPath); err != nil {
		t.Fatalf("expected dir skill to remain: %v", err)
	}

	// 2. kind="dir" 删除目录
	msg = d.DeleteSkill("scheduled-tasks", "dir")
	if !strings.Contains(msg, "scheduled-tasks/") {
		t.Fatalf("unexpected msg: %q", msg)
	}
	if _, err := os.Stat(dirPath); !os.IsNotExist(err) {
		t.Fatalf("expected dir skill to be removed")
	}

	// 3. 非法名称（路径穿越）被拦截
	bad := d.DeleteSkill("../etc/passwd", "all")
	if !strings.Contains(bad, "不合法") {
		t.Fatalf("expected invalid name rejection, got: %q", bad)
	}
}
