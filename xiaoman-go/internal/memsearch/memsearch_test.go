package memsearch

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestHybridSearchFTSAndArchive(t *testing.T) {
	dir := t.TempDir()
	archDir := filepath.Join(dir, "notebook", "archive")
	if err := os.MkdirAll(archDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "memory.md"), []byte("# 长期记忆\n- 荣耀 MagicOS 保活需要开通知权限与忽略电池优化。\n"), 0o644)
	_ = os.WriteFile(filepath.Join(archDir, "zerotier-libzt.md"), []byte("# ZeroTier Rust 代理\n使用 libztproxy.so 实现零依赖内网穿透。\n"), 0o644)

	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	eng, err := New(sqlDB, dir, EmbedConfig{})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	n, err := eng.Sync(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("Sync got n=%d err=%v, want 2", n, err)
	}

	hits, err := eng.Search(context.Background(), "MagicOS 保活", "all", 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("Search MagicOS failed: hits=%v err=%v", hits, err)
	}
	if hits[0].Path != "memory.md" {
		t.Fatalf("expected memory.md first, got %s", hits[0].Path)
	}

	hits2, err := eng.Search(context.Background(), "内网穿透 libzt", "archive", 5)
	if err != nil || len(hits2) == 0 || hits2[0].Path != "notebook/archive/zerotier-libzt.md" {
		t.Fatalf("Search archive failed: hits=%v err=%v", hits2, err)
	}
}
