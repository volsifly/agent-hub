package agycli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveProjectID(t *testing.T) {
	dir := t.TempDir()
	metaPath := filepath.Join(dir, "conversation_metadata.json")
	content := `{
  "conversations": {
    "c1": {
      "summary": {
        "ID": "c1",
        "UpdatedAt": "2026-12-20T01:00:00Z",
        "WorkspaceURIs": ["file:///home/u/work/app"],
        "AppDataDir": "antigravity",
        "ProjectID": "desktop-proj-1"
      }
    },
    "c2": {
      "summary": {
        "ID": "c2",
        "UpdatedAt": "2026-12-19T01:00:00Z",
        "WorkspaceURIs": ["file:///home/u/work/app", "file:///home/u/work/other"],
        "AppDataDir": "antigravity-cli",
        "ProjectID": "cli-proj-multi"
      }
    },
    "c3": {
      "summary": {
        "ID": "c3",
        "UpdatedAt": "2026-12-18T01:00:00Z",
        "WorkspaceURIs": ["file:///home/u/work/app"],
        "AppDataDir": "antigravity-cli",
        "ProjectID": "cli-proj-exact"
      }
    },
    "c4": {
      "summary": {
        "ID": "c4",
        "UpdatedAt": "2026-12-23T01:00:00Z",
        "WorkspaceURIs": ["file:///home/u/work/app"],
        "AppDataDir": "antigravity-cli",
        "ProjectID": "default-cli-project"
      }
    },
    "c5": {
      "summary": {
        "ID": "c5",
        "UpdatedAt": "2026-12-22T01:00:00Z",
        "WorkspaceURIs": ["file:///home/u/%E6%96%87%E6%A1%A3/demo"],
        "AppDataDir": "antigravity-cli",
        "ProjectID": "cli-proj-zh"
      }
    }
  }
}`
	if err := os.WriteFile(metaPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	// 1) 优先 antigravity-cli + 单目录精确匹配，且跳过 default-cli-project
	if got := ResolveProjectID("/home/u/work/app", metaPath); got != "cli-proj-exact" {
		t.Errorf("ResolveProjectID(/home/u/work/app) = %q, want %q", got, "cli-proj-exact")
	}
	// 2) 多目录包含匹配也能命中
	if got := ResolveProjectID("/home/u/work/other", metaPath); got != "cli-proj-multi" {
		t.Errorf("ResolveProjectID(/home/u/work/other) = %q, want %q", got, "cli-proj-multi")
	}
	// 3) URL 编码的中文路径能正确解码匹配
	if got := ResolveProjectID("/home/u/文档/demo", metaPath); got != "cli-proj-zh" {
		t.Errorf("ResolveProjectID(/home/u/文档/demo) = %q, want %q", got, "cli-proj-zh")
	}
	// 4) 未匹配目录返回空字符串
	if got := ResolveProjectID("/home/u/work/unknown", metaPath); got != "" {
		t.Errorf("ResolveProjectID(unknown) = %q, want empty", got)
	}
}

func TestDeriveTitle(t *testing.T) {
	if got := deriveTitle("\n  ## 修复小满派发 agy 的目录问题  \n更多细节"); got != "修复小满派发 agy 的目录问题" {
		t.Errorf("deriveTitle() = %q", got)
	}
	if got := deriveTitle("<task>\n帮我检查一下登录接口报错\n</task>"); got != "帮我检查一下登录接口报错" {
		t.Errorf("deriveTitle(<task>) = %q", got)
	}
	long := "这是一个非常非常非常非常非常非常非常非常非常非常非常非常非常长的中文任务标题测试"
	got := deriveTitle(long)
	if len([]rune(got)) != 33 { // 32 + "…"
		t.Errorf("deriveTitle(long) len=%d (%q), want 33", len([]rune(got)), got)
	}
}
