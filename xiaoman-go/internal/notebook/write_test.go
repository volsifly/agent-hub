package notebook

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRewriteBackupGuardAndRetention(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	write := func(i int) error {
		_, err := s.Write("demo", "测试", fmt.Sprintf("版本%d", i), "done", "rewrite", "")
		return err
	}
	if err := write(0); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, ".backup")
	if err := os.WriteFile(p, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := write(1); err == nil {
		t.Fatal("备份失败仍覆写")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 21; i++ {
		if err := write(i); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			files, err := os.ReadDir(p)
			if err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
			b, err := os.ReadFile(filepath.Join(p, files[0].Name()))
			if err != nil || string(b) != "---\nstatus: done\n---\n# 测试\n\n版本0\n" {
				t.Fatal(string(b), err)
			}
		}
	}
	files, err := os.ReadDir(p)
	if err != nil || len(files) != 20 {
		t.Fatal(files, err)
	}
	for i, f := range files {
		b, err := os.ReadFile(filepath.Join(p, f.Name()))
		if err != nil || string(b) != fmt.Sprintf("---\nstatus: done\n---\n# 测试\n\n版本%d\n", i+1) {
			t.Fatal(string(b), err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, indexName)); !os.IsNotExist(err) {
		t.Fatal("未传引用时不应创建索引")
	}
}
