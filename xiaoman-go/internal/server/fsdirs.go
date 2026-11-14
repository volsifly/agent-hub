// fsdirs.go 管理页「新增工作区」目录浏览接口（只读）。
//
// GET /admin/api/fs/dirs?path=/abs/path
//   - path 为空 → 返回当前用户 home 目录下的子目录；
//   - 只列子目录不列文件，附绝对路径与是否 git 仓库顶层；
//   - 不跟随符号链接（symlink 目录不列出、不递归），无任何写操作；
//   - path 不存在 / 不是目录 / 无读权限 → 明确错误 JSON（不 500 崩）。
package server

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// dirEntryView 单个子目录出参。
type dirEntryView struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsGit bool   `json:"is_git"`
}

// maxDirs 单次返回子目录上限（防御 /usr 这类巨型目录撑爆响应）。
const maxDirs = 500

// adminListDirs 目录浏览（管理页选工作区路径用）。
func (s *Server) adminListDirs(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("path"))
	dir := raw
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			errJSON(w, 500, "无法获取用户 home 目录："+err.Error())
			return
		}
		dir = home
	}
	if !filepath.IsAbs(dir) {
		errJSON(w, 400, "path 必须为绝对路径："+dir)
		return
	}
	dir = filepath.Clean(dir)
	// Lstat：目标本身是符号链接时不跟进（按链接本体判断）。
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			errJSON(w, 404, "目录不存在："+dir)
		} else {
			errJSON(w, 500, "访问路径失败："+err.Error())
		}
		return
	}
	if !info.IsDir() {
		errJSON(w, 400, "path 不是目录："+dir)
		return
	}
	// ReadDir 返回的 entry.IsDir() 基于类型位：符号链接（即使指向目录）为 false，
	// 天然满足「不跟随符号链接」。
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsPermission(err) {
			errJSON(w, 403, "无读权限："+dir)
		} else {
			errJSON(w, 500, "读取目录失败："+err.Error())
		}
		return
	}
	dirs := make([]dirEntryView, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue // 只列目录；文件与符号链接一律跳过
		}
		p := filepath.Join(dir, e.Name())
		dirs = append(dirs, dirEntryView{Name: e.Name(), Path: p, IsGit: isGitRepoTop(p)})
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	truncated := false
	if len(dirs) > maxDirs {
		dirs = dirs[:maxDirs]
		truncated = true
	}
	parent := ""
	if parentDir := filepath.Dir(dir); parentDir != dir {
		parent = parentDir
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": dir, "parent": parent,
		"dirs": dirs, "total": len(dirs), "truncated": truncated,
	})
}

// isGitRepoTop 该目录是否为 git 仓库顶层（仅探测 .git 存在，不执行 git 命令）。
// .git 可以是目录（普通仓库）或文件（worktree / submodule）。
func isGitRepoTop(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	return st.IsDir() || st.Mode().IsRegular()
}
