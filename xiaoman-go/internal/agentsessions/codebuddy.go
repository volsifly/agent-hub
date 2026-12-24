package agentsessions

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xiaoman/internal/db"
)

// CodebuddyProjectDir CodeBuddy 将会话按工作目录隔离存放在
// ~/.codebuddy/projects/<cwd 去掉开头 / 后把 / 替换为 ->/<session_id>.jsonl。
func CodebuddyProjectDir(cwd string) string {
	p := strings.TrimPrefix(NormalizePath(cwd), "/")
	return strings.ReplaceAll(p, "/", "-")
}

// ReadCodebuddyJSONLHead 从会话 JSONL 头部读取 (sessionId, cwd)。
// CodeBuddy 真实 JSONL 头部常把 cwd（第 2 行 file-history-snapshot）与
// sessionId（第 3 行 session-meta）分写在不同行，需跨行累计而非要求同行命中；
// 若头部缺少 sessionId，回退取文件名（去掉 .jsonl 后缀）。
func ReadCodebuddyJSONLHead(path string) (string, string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	br := bufio.NewScanner(f)
	br.Buffer(make([]byte, 4096), 1024*1024)
	var sid, cwd string
	for i := 0; i < 20 && br.Scan(); i++ {
		var obj map[string]any
		if json.Unmarshal(br.Bytes(), &obj) != nil {
			continue
		}
		if sid == "" {
			if s, ok := obj["sessionId"].(string); ok && strings.TrimSpace(s) != "" {
				sid = strings.TrimSpace(s)
			}
		}
		if cwd == "" {
			if c, ok := obj["cwd"].(string); ok && strings.TrimSpace(c) != "" {
				cwd = strings.TrimSpace(c)
			}
		}
		if sid != "" && cwd != "" {
			return sid, cwd
		}
	}
	if sid == "" {
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if base != "" && !strings.ContainsAny(base, `/\`) {
			sid = base
		}
	}
	return sid, cwd
}

// CodebuddySessionExists 校验 session_id 在当前工作目录下是否真实存在。
// 返回 (exists, ownerCwd)：会话存在但属于其它工作目录时 exists=false、ownerCwd 为其实际目录，
// 便于调用方明确报错（CodeBuddy --resume 不允许跨目录续接）。
func CodebuddySessionExists(cliSessionID, cwd string) (bool, string) {
	cliSessionID = strings.TrimSpace(cliSessionID)
	if cliSessionID == "" || strings.ContainsAny(cliSessionID, `/\`) {
		return false, ""
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false, ""
	}
	root := filepath.Join(home, ".codebuddy", "projects")
	target := filepath.Join(root, CodebuddyProjectDir(cwd), cliSessionID+".jsonl")
	if st, err := os.Stat(target); err == nil && st.Size() > 0 {
		return true, ""
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, e.Name(), cliSessionID+".jsonl")
		if st, err := os.Stat(p); err == nil && st.Size() > 0 {
			_, owner := ReadCodebuddyJSONLHead(p)
			if owner == "" {
				owner = "/" + strings.ReplaceAll(e.Name(), "-", "/")
			}
			return false, NormalizePath(owner)
		}
	}
	return false, ""
}

// ResolveCodebuddyResumeCwd 解析并校验 CodeBuddy 续接时应使用的工作目录。
// 规则：
//  1. 会话绑定已记录创建时的绝对工作目录（boundCwd 非空）：优先使用 boundCwd；
//     若该绑定目录在磁盘上不存在，明确报错拒绝续接，绝不回退到 dispatchCwd 或新建会话。
//  2. 历史会话兼容（boundCwd 为空，如旧库无 project_path 或外部显式 session_id）：
//     先查 dispatchCwd 下是否存在该会话；若不存在但 ~/.codebuddy/projects 中能定位到
//     其真实所属目录 ownerCwd，且 ownerCwd 在磁盘上存在，则使用 ownerCwd；否则报错拒绝。
func ResolveCodebuddyResumeCwd(database *db.DB, sessionKey, cliSessionID, boundCwd, dispatchCwd string) (string, error) {
	isExistingDir := func(dir string) bool {
		if dir == "" || !filepath.IsAbs(dir) {
			return false
		}
		st, err := os.Stat(dir)
		return err == nil && st.IsDir()
	}

	normBound := NormalizePath(boundCwd)
	normDispatch := NormalizePath(dispatchCwd)

	// 1. 会话绑定已记录创建时的绝对工作目录：
	//    - 若与本次 dispatchCwd 相同，直接走标准校验（兼容同目录在途排队）；
	//    - 若与本次 dispatchCwd 不同（如派发切到了子目录），优先纠偏到 boundCwd；
	//      若 boundCwd 在磁盘上不存在或校验失败，明确报错拒绝续接。
	if normBound != "" {
		if normBound == normDispatch {
			if err := ValidateCodebuddyResume(database, sessionKey, cliSessionID, normDispatch); err != nil {
				return "", err
			}
			return normDispatch, nil
		}
		if isExistingDir(normBound) {
			if err := ValidateCodebuddyResume(database, sessionKey, cliSessionID, normBound); err == nil {
				return normBound, nil
			}
		}
		return "", ValidateCodebuddyResume(database, sessionKey, cliSessionID, normDispatch)
	}

	// 2. 历史会话 / 未登记外部会话兼容（boundCwd 为空）：
	//    先查 dispatchCwd 下是否存在；若不存在但 ~/.codebuddy/projects 中能定位到
	//    其真实所属目录 ownerCwd 且磁盘目录真实存在，则自动纠偏到 ownerCwd；
	//    否则走标准校验返回明确错误（含「其它工作目录」提示或放行同目录在途排队）。
	exists, ownerCwd := CodebuddySessionExists(cliSessionID, normDispatch)
	if exists {
		return normDispatch, nil
	}
	if ownerCwd != "" && isExistingDir(ownerCwd) {
		if err := ValidateCodebuddyResume(database, sessionKey, cliSessionID, ownerCwd); err == nil {
			return ownerCwd, nil
		}
	}
	if err := ValidateCodebuddyResume(database, sessionKey, cliSessionID, normDispatch); err != nil {
		return "", err
	}
	return normDispatch, nil
}

// ValidateCodebuddyResume 派发前校验 CodeBuddy 续接目标在当前 cwd 下是否真实存在。
// 若同 (codebuddy, cliSessionID, cwd) 正有 running/queued 执行在途（刚通过 --session-id
// 预生成尚未落盘 .jsonl），允许后续同会话任务正常排队；否则不存在或跨目录一律明确报错，
// 保留原绑定且绝不静默新建会话冒充续接。
func ValidateCodebuddyResume(database *db.DB, sessionKey, cliSessionID, cwd string) error {
	normCwd := NormalizePath(cwd)
	exists, ownerCwd := CodebuddySessionExists(cliSessionID, normCwd)
	if exists {
		return nil
	}
	if ownerCwd != "" {
		return fmt.Errorf("会话续接失败（session_key=%s，session_id=%s）：该会话属于其它工作目录 %s，当前工作目录 %s 下不存在（CodeBuddy --resume 按工作目录隔离，不支持跨目录续接）；已保留原绑定，已拒绝自动新建会话冒充续接",
			sessionKey, cliSessionID, ownerCwd, normCwd)
	}
	if database != nil {
		if inFlight, err := database.HasInFlightRunForCLISession("codebuddy", cliSessionID, normCwd); err == nil && inFlight {
			return nil
		}
	}
	return fmt.Errorf("会话续接失败（session_key=%s，session_id=%s）：在 CodeBuddy 会话存储中不存在（cwd=%s）；已保留原绑定，已拒绝自动新建会话冒充续接（如需新建请更换 session_key 或显式指定 force_new_session）",
		sessionKey, cliSessionID, normCwd)
}
