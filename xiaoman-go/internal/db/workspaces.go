// workspaces.go workspaces 表读写 + 记忆台账导入（对应 app/workspaces.py）。
// 任务说明统一入库 task_desc 字段（旧「目录内 TASK.md 文件」方案已移除）。
package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// MaxTaskDescBytes task_desc 单条写入上限（与管理页编辑上限同量级，防失控写入）。
const MaxTaskDescBytes = 512 * 1024

// ErrWorkspaceNameTaken 工作区名称唯一冲突（管理 API 据此映射 409）。
var ErrWorkspaceNameTaken = errors.New("工作区名称已存在")

// Workspace workspaces 表行。
type Workspace struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	Summary   string `json:"summary"`
	Agents    string `json:"agents"`
	LastTask  string `json:"last_task"`
	TaskDesc  string `json:"task_desc"` // 任务说明全文（空 = 无任务说明）
	UpdatedAt string `json:"updated_at"`
}

const workspaceCols = `id, name, path, summary, agents, last_task, task_desc, updated_at`

func scanWorkspace(scan func(dest ...any) error) (Workspace, error) {
	var w Workspace
	err := scan(&w.ID, &w.Name, &w.Path, &w.Summary, &w.Agents, &w.LastTask, &w.TaskDesc, &w.UpdatedAt)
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

// WorkspaceWrite 工作区统一写入参数。
//
// 定位：ID>0 按 id 更新（Name 非空时连同改名）；ID==0 按 name 新建或更新。
// 字段：指针为 nil 表示保留原值（新建时取空串默认值）；非 nil 表示覆盖
// （可为空串清空；path 除外，path 必须为非空绝对路径）。
// 内部工具（upsert_workspace / update_workspace_task / touch_workspace）与
// 管理 API 共用同一个数据访问入口 UpsertWorkspace，不各写一套 SQL。
type WorkspaceWrite struct {
	ID       int64
	Name     string
	Path     *string
	Summary  *string
	Agents   *string
	LastTask *string
	TaskDesc *string
}

// strPtrOrNil 非空字符串转指针（空串 → nil，表示「未提供/保留原值」）。
func strPtrOrNil(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// nullStr 指针字段转 SQL 值：nil → NULL（COALESCE 保留原值），非 nil → 去空白后覆盖。
func nullStr(p *string) any {
	if p == nil {
		return nil
	}
	return strings.TrimSpace(*p)
}

// nullRaw 指针字段转 SQL 值（不去空白）：task_desc 全文用，保留原始换行与缩进。
func nullRaw(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func wrapWorkspaceErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: workspaces.name") {
		return ErrWorkspaceNameTaken
	}
	return err
}

// UpsertWorkspace 工作区唯一写入口：新建 / 更新 / 改名 / 清空字段都走这里，
// 立即落库、无缓存。按 id 更新时目标不存在返回 (nil, nil)；名称冲突返回
// ErrWorkspaceNameTaken。task_desc 覆盖语义：nil 保留原值，非 nil（含空串）整体覆写。
func (d *DB) UpsertWorkspace(in WorkspaceWrite) (*Workspace, error) {
	name := strings.TrimSpace(in.Name)
	path := ""
	if in.Path != nil {
		path = strings.TrimSpace(*in.Path)
	}
	if in.ID <= 0 && name == "" {
		return nil, fmt.Errorf("工作区名称不能为空")
	}
	if path != "" && !filepath.IsAbs(path) {
		return nil, fmt.Errorf("工作区路径必须为绝对路径：%s", path)
	}
	if in.TaskDesc != nil && len(*in.TaskDesc) > MaxTaskDescBytes {
		return nil, fmt.Errorf("任务说明 %d 字节超过上限 %dKB",
			len(*in.TaskDesc), MaxTaskDescBytes/1024)
	}
	if in.ID > 0 {
		res, err := d.conn.Exec(`UPDATE workspaces SET
				name = CASE WHEN ? = '' THEN name ELSE ? END,
				path = COALESCE(?, path),
				summary = COALESCE(?, summary),
				agents = COALESCE(?, agents),
				last_task = COALESCE(?, last_task),
				task_desc = COALESCE(?, task_desc),
				updated_at = ?
			WHERE id = ?`,
			name, name, nullStr(in.Path), nullStr(in.Summary), nullStr(in.Agents),
			nullStr(in.LastTask), nullRaw(in.TaskDesc), Now(), in.ID)
		if err != nil {
			return nil, wrapWorkspaceErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, nil
		}
		return d.GetWorkspaceByID(in.ID)
	}
	// 按名定位：新行 INSERT，已有行 UPDATE（COALESCE(?, col) 未提供保留原值）。
	// 不用 INSERT ... ON CONFLICT：excluded.* 取的是 VALUES 表达式计算后的值，
	// NULL 传进去会在 VALUES 里被 COALESCE 成 ''，导致 UPDATE 分支无法区分
	// 「未提供」与「清空」。
	existing, err := d.GetWorkspaceByName(name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		if path == "" {
			return nil, fmt.Errorf("创建工作区必须提供 path（绝对路径）")
		}
		if _, err := d.conn.Exec(`INSERT INTO workspaces(name,path,summary,agents,last_task,task_desc,updated_at)
			VALUES(?,?,COALESCE(?,''),COALESCE(?,''),COALESCE(?,''),COALESCE(?,''),?)`,
			name, path, nullStr(in.Summary), nullStr(in.Agents),
			nullStr(in.LastTask), nullRaw(in.TaskDesc), Now()); err != nil {
			return nil, wrapWorkspaceErr(err)
		}
	} else {
		if _, err := d.conn.Exec(`UPDATE workspaces SET
				path = COALESCE(?, path),
				summary = COALESCE(?, summary),
				agents = COALESCE(?, agents),
				last_task = COALESCE(?, last_task),
				task_desc = COALESCE(?, task_desc),
				updated_at = ?
			WHERE name = ?`,
			nullStr(in.Path), nullStr(in.Summary), nullStr(in.Agents),
			nullStr(in.LastTask), nullRaw(in.TaskDesc), Now(), name); err != nil {
			return nil, wrapWorkspaceErr(err)
		}
	}
	return d.GetWorkspaceByName(name)
}

// TouchWorkspace 任务结束后更新指定工作区的最近任务（summary 非空时同步更新）。
func (d *DB) TouchWorkspace(name, lastTask, summary string) (*Workspace, error) {
	name = strings.TrimSpace(name)
	lastTask = strings.TrimSpace(lastTask)
	if name == "" || lastTask == "" {
		return nil, fmt.Errorf("工作区名称和最近任务不能为空")
	}
	existing, err := d.GetWorkspaceByName(name)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, fmt.Errorf("工作区不存在：%s", name)
	}
	return d.UpsertWorkspace(WorkspaceWrite{Name: name, LastTask: &lastTask, Summary: strPtrOrNil(summary)})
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

// GetWorkspaceByID 按 id 取工作区。
func (d *DB) GetWorkspaceByID(id int64) (*Workspace, error) {
	row := d.conn.QueryRow(`SELECT `+workspaceCols+` FROM workspaces WHERE id = ?`, id)
	w, err := scanWorkspace(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &w, nil
}

// DeleteWorkspace 按 id 删除工作区台账记录（只删记录，不动磁盘目录）。
// 返回是否真的删除了行。
func (d *DB) DeleteWorkspace(id int64) (bool, error) {
	res, err := d.conn.Exec(`DELETE FROM workspaces WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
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

// SyncWorkspacesFromMemory 记忆台账 → workspaces 表（只对新增/变化的条目 upsert；
// 不触碰 task_desc——记忆台账里没有该字段，保留原值）。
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
		path := row["path"]
		if _, err := d.UpsertWorkspace(WorkspaceWrite{
			Name:     row["name"],
			Path:     &path,
			Summary:  strPtrOrNil(row["summary"]),
			Agents:   strPtrOrNil(row["agents"]),
			LastTask: strPtrOrNil(row["last_task"]),
		}); err != nil {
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
// taskDigest 为每行提供「任务说明」摘要（由调用方从 task_desc 实时取数，可为 nil）；
// 摘要缺失时该行标注「无」；超出预算的工作区整行丢弃并提示改用工具查询。
func (d *DB) PromptSection(limit int, taskDigest func(Workspace) string) string {
	rows, err := d.ListWorkspaces()
	if err != nil || len(rows) == 0 {
		return ""
	}
	header := "## 工作区台账（候选运行目录）\n" +
		"派发前按台账选择工作目录；「任务说明」存于台账 task_desc 字段（入库维护），" +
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
