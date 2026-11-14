// workspaces.go workspaces 表读写 + 记忆台账导入（对应 app/workspaces.py）。
package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Workspace workspaces 表行。
type Workspace struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Summary   string `json:"summary"`
	Agents    string `json:"agents"`
	LastTask  string `json:"last_task"`
	TaskFile  string `json:"task_file"` // 任务说明文件名（空 = 默认 TASK.md，见 internal/wstask）
	UpdatedAt string `json:"updated_at"`
}

const workspaceCols = `id, name, path, summary, agents, last_task, task_file, updated_at`

func scanWorkspace(scan func(dest ...any) error) (Workspace, error) {
	var w Workspace
	err := scan(&w.ID, &w.Name, &w.Path, &w.Summary, &w.Agents, &w.LastTask, &w.TaskFile, &w.UpdatedAt)
	return w, err
}

// ListWorkspaces 全部工作区（按更新时间倒序）。
func (d *DB) ListWorkspaces() ([]Workspace, error) {
	rows, err := d.conn.Query(
		`SELECT ` + workspaceCols + ` FROM workspaces ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

const workspaceUpsertSQL = `INSERT INTO workspaces(name,path,summary,agents,last_task,task_file,updated_at)
	VALUES(?,?,?,?,?,?,?) ON CONFLICT(name) DO UPDATE SET path=excluded.path,
	summary=CASE WHEN excluded.summary='' THEN workspaces.summary ELSE excluded.summary END,
	agents=CASE WHEN excluded.agents='' THEN workspaces.agents ELSE excluded.agents END,
	last_task=CASE WHEN excluded.last_task='' THEN workspaces.last_task ELSE excluded.last_task END,
	task_file=CASE WHEN excluded.task_file='' THEN workspaces.task_file ELSE excluded.task_file END,
	updated_at=excluded.updated_at`

// UpsertWorkspace 创建或更新工作区（path 必须为绝对路径；taskFile 为任务说明
// 文件名，留空保留原值，新记录留空表示使用默认 TASK.md）。
func (d *DB) UpsertWorkspace(name, path, summary, agents, lastTask, taskFile string) (*Workspace, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("工作区名称不能为空")
	}
	if !filepath.IsAbs(strings.TrimSpace(path)) {
		return nil, fmt.Errorf("工作区路径必须为绝对路径")
	}
	if _, err := d.conn.Exec(workspaceUpsertSQL, name, strings.TrimSpace(path),
		strings.TrimSpace(summary), strings.TrimSpace(agents),
		strings.TrimSpace(lastTask), strings.TrimSpace(taskFile), Now()); err != nil {
		return nil, err
	}
	return d.GetWorkspaceByName(name)
}

// TouchWorkspace 任务结束后更新指定工作区的最近任务。
func (d *DB) TouchWorkspace(name, lastTask, summary string) (*Workspace, error) {
	name = strings.TrimSpace(name)
	lastTask = strings.TrimSpace(lastTask)
	if name == "" || lastTask == "" {
		return nil, fmt.Errorf("工作区名称和最近任务不能为空")
	}
	res, err := d.conn.Exec(
		`UPDATE workspaces SET last_task=?, summary=CASE WHEN ?='' THEN summary ELSE ? END,
		 updated_at=? WHERE name=?`,
		lastTask, strings.TrimSpace(summary), strings.TrimSpace(summary), Now(), name)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("工作区不存在：%s", name)
	}
	return d.GetWorkspaceByName(name)
}

// GetWorkspaceByName 按名称取工作区。
func (d *DB) GetWorkspaceByName(name string) (*Workspace, error) {
	row := d.conn.QueryRow(`SELECT `+workspaceCols+` FROM workspaces WHERE name = ?`, name)
	w, err := scanWorkspace(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &w, nil
}

// FindWorkspaces 按关键词模糊搜索名称、路径或用途。
func (d *DB) FindWorkspaces(query string) ([]Workspace, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []Workspace{}, nil
	}
	pattern := "%" + escapeLike(query) + "%"
	rows, err := d.conn.Query(
		`SELECT `+workspaceCols+` FROM workspaces
		 WHERE name LIKE ? ESCAPE '\' OR path LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\'
		 ORDER BY updated_at DESC, id DESC`, pattern, pattern, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

var (
	memorySectionRe = regexp.MustCompile(`(?m)^##\s+工作区台账\s*$`)
	memoryNextH2Re  = regexp.MustCompile(`(?m)^##\s+`)
	memoryHeaderRe  = regexp.MustCompile(`(?m)^###\s+(.+?)\s*$`)
	memoryFieldRe   = regexp.MustCompile(`(?m)^\s*[-*]\s*(路径|主要内容|占用者|常用 agent|最近任务)[：:]\s*(.*?)\s*$`)
	suffixParenRe   = regexp.MustCompile(`\s*[（(][^（）()]*[）)]\s*$`)
)

// splitBlocks 按 "### " 标题切块（Go regexp 无 lookahead，手工切分等价 (?m)(?=^###\s+)）。
func splitBlocks(section string) []string {
	var blocks []string
	var cur []string
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "###") && len(cur) > 0 {
			blocks = append(blocks, strings.Join(cur, "\n"))
			cur = []string{}
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		blocks = append(blocks, strings.Join(cur, "\n"))
	}
	return blocks
}

// ParseMemoryWorkspaces 解析 memory.md 的「## 工作区台账」章节（对应 workspaces.parse_memory）。
func ParseMemoryWorkspaces(text string) []map[string]string {
	loc := memorySectionRe.FindStringIndex(text)
	if loc == nil {
		return nil
	}
	section := text[loc[1]:]
	// 截到下一个 ## 标题为止
	if next := memoryNextH2Re.FindStringIndex(section); next != nil {
		section = section[:next[0]]
	}
	var records []map[string]string
	for _, block := range splitBlocks(section) {
		h := memoryHeaderRe.FindStringSubmatch(block)
		if h == nil {
			continue
		}
		name := strings.TrimSpace(suffixParenRe.ReplaceAllString(h[1], ""))
		fields := map[string]string{}
		for _, f := range memoryFieldRe.FindAllStringSubmatch(block, -1) {
			fields[f[1]] = strings.Trim(strings.TrimSpace(f[2]), "`")
		}
		path := fields["路径"]
		if name == "" || path == "" || !filepath.IsAbs(path) {
			continue
		}
		agents := fields["占用者"]
		if agents == "" {
			agents = fields["常用 agent"]
		}
		records = append(records, map[string]string{
			"name": name, "path": path,
			"summary": fields["主要内容"], "agents": agents,
			"last_task": fields["最近任务"],
		})
	}
	return records
}

// SyncWorkspacesFromMemory 记忆台账 → workspaces 表（只对新增/变化的条目 upsert）。
func (d *DB) SyncWorkspacesFromMemory(text string) (int, error) {
	changed := 0
	for _, row := range ParseMemoryWorkspaces(text) {
		b, _ := json.Marshal(row)
		digest := sha256.Sum256(b)
		hash := hex.EncodeToString(digest[:])
		var prevHash string
		var exists bool
		err := d.conn.QueryRow(
			`SELECT source_hash FROM workspace_memory_imports WHERE name=?`, row["name"],
		).Scan(&prevHash)
		if err == nil {
			var n int
			_ = d.conn.QueryRow(
				`SELECT COUNT(*) FROM workspaces WHERE name=?`, row["name"]).Scan(&n)
			exists = n > 0
		}
		if prevHash == hash && exists {
			continue
		}
		if _, err := d.conn.Exec(workspaceUpsertSQL, row["name"], row["path"],
			row["summary"], row["agents"], row["last_task"], "", Now()); err != nil {
			return changed, err
		}
		if _, err := d.conn.Exec(
			`INSERT INTO workspace_memory_imports(name,source_hash) VALUES(?,?)
			 ON CONFLICT(name) DO UPDATE SET source_hash=excluded.source_hash`,
			row["name"], hash); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

// PromptSection 工作区台账 → 系统提示段落（有界清单，总长不超过 limit 字）。
// taskDigest 为每行提供「任务说明」摘要（由调用方实时读磁盘，可为 nil）；
// 摘要缺失时该行标注「无」；超出预算的工作区整行丢弃并提示改用工具查询。
func (d *DB) PromptSection(limit int, taskDigest func(Workspace) string) string {
	rows, err := d.ListWorkspaces()
	if err != nil || len(rows) == 0 {
		return ""
	}
	header := "## 工作区台账（候选运行目录）\n" +
		"派发前按台账选择工作目录；「任务说明」来自各目录内的说明文件（默认 TASK.md），" +
		"需要全文用 read_workspace_task；任务结束后调用 touch_workspace 更新。\n"
	short := func(v string) string {
		v = strings.Join(strings.Fields(v), " ")
		if len([]rune(v)) > 90 {
			v = string([]rune(v)[:90])
		}
		return v
	}
	var lines []string
	for _, row := range rows {
		digest := "无"
		if taskDigest != nil {
			if v := strings.TrimSpace(taskDigest(row)); v != "" {
				digest = v
			}
		}
		line := fmt.Sprintf("%s | %s | %s | 任务说明: %s | 最近任务: %s",
			row.Name, row.Path, short(row.Summary), short(digest), short(row.LastTask))
		if len(header)+sumLen(lines)+len(line)+1 > limit {
			break
		}
		lines = append(lines, line)
	}
	if len(lines) < len(rows) {
		note := "更多工作区请调用 list_workspaces / find_workspace。"
		for len(lines) > 0 && len(header)+sumLen(lines)+len(note) > limit {
			lines = lines[:len(lines)-1]
		}
		if len(header)+sumLen(lines)+len(note) <= limit {
			lines = append(lines, note)
		}
	}
	out := header + strings.Join(lines, "\n")
	if len([]rune(out)) > limit {
		out = string([]rune(out)[:limit])
	}
	return out
}

func sumLen(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(l) + 1
	}
	return n
}
