package agycli

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type metadataFile struct {
	Conversations map[string]metadataEntry `json:"conversations"`
}

type metadataEntry struct {
	Summary *conversationSummary `json:"summary"`
}

type conversationSummary struct {
	ID            string   `json:"ID"`
	UpdatedAt     string   `json:"UpdatedAt"`
	WorkspaceURIs []string `json:"WorkspaceURIs"`
	AppDataDir    string   `json:"AppDataDir"`
	ProjectID     string   `json:"ProjectID"`
}

// DefaultMetadataPath 返回 agy 本机缓存的会话元数据路径。
func DefaultMetadataPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "cache", "conversation_metadata.json")
}

// ResolveProjectID 根据目标工作目录 cwd，从 agy 本机 conversation_metadata.json
// 中自动查找匹配的 ProjectID（跳过 default-cli-project 与 outside-of-project）。
//
// 优先级：
//  1. AppDataDir == "antigravity-cli" 优先于其他（桌面端 antigravity 的 project 在 CLI server 中可能不存在）；
//  2. 单工作区精确匹配优先于多工作区包含匹配；
//  3. UpdatedAt 最新优先。
//
// 未找到匹配项时返回空字符串，调用侧不传 --project，自然回退默认行为。
func ResolveProjectID(cwd, metadataPath string) string {
	normCwd := normalizePath(cwd)
	if normCwd == "" {
		return ""
	}
	if metadataPath == "" {
		metadataPath = DefaultMetadataPath()
	}
	if metadataPath == "" {
		return ""
	}
	raw, err := os.ReadFile(metadataPath)
	if err != nil {
		return ""
	}
	var mf metadataFile
	if err := json.Unmarshal(raw, &mf); err != nil {
		return ""
	}

	type candidate struct {
		projectID string
		isCLI     bool
		exact     bool
		updatedAt string
	}
	var best *candidate

	for _, entry := range mf.Conversations {
		s := entry.Summary
		if s == nil {
			continue
		}
		pid := strings.TrimSpace(s.ProjectID)
		if pid == "" || pid == "default-cli-project" || pid == "outside-of-project" {
			continue
		}
		matched := false
		for _, rawURI := range s.WorkspaceURIs {
			if uriToPath(rawURI) == normCwd {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		cand := candidate{
			projectID: pid,
			isCLI:     s.AppDataDir == "antigravity-cli",
			exact:     len(s.WorkspaceURIs) == 1,
			updatedAt: s.UpdatedAt,
		}
		if best == nil || isBetter(cand.isCLI, cand.exact, cand.updatedAt, best.isCLI, best.exact, best.updatedAt) {
			c := cand
			best = &c
		}
	}
	if best == nil {
		return ""
	}
	return best.projectID
}

func isBetter(aCLI, aExact bool, aUpdated string, bCLI, bExact bool, bUpdated string) bool {
	if aCLI != bCLI {
		return aCLI
	}
	if aExact != bExact {
		return aExact
	}
	return aUpdated > bUpdated
}

func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = home + strings.TrimPrefix(p, "~")
		}
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return filepath.Clean(p)
}

func uriToPath(rawURI string) string {
	rawURI = strings.TrimSpace(rawURI)
	if rawURI == "" {
		return ""
	}
	if strings.HasPrefix(rawURI, "file://") {
		if u, err := url.Parse(rawURI); err == nil {
			p := u.Path
			if decoded, derr := url.PathUnescape(p); derr == nil {
				p = decoded
			}
			return filepath.Clean(p)
		}
		p := strings.TrimPrefix(rawURI, "file://")
		if decoded, derr := url.PathUnescape(p); derr == nil {
			p = decoded
		}
		return filepath.Clean(p)
	}
	return filepath.Clean(rawURI)
}
