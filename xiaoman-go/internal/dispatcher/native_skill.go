package dispatcher

// 本文件把 data/skills/<name>/SKILL.md 暴露为 eino 原生 skill.Backend。
//
// 框架侧的按需加载证据（eino v0.9.23 adk/middlewares/skill）：
//   - skill.go:275-279  BeforeAgent 把 skill 工具注入 runCtx.Tools，并把
//     "渐进式展示"说明追加到 runCtx.Instruction；
//   - skill.go:381-413  skill 工具的 Info() 只调用 Backend.List() 取 FrontMatter
//     （name + description），渲染进 <available_skills> 工具描述；不返回正文；
//   - skill.go:419-441  InvokableRun() 在模型真正调用 skill(name) 时才调用
//     Backend.Get(name) 拿全文；skill.go:486-508 把 SKILL.md 正文作为工具结果返回。
//
// 即：名称/描述常驻（工具描述里），正文只有模型决定调用 skill(name) 时才由框架读取注入。
// 调度层不再自己拼 system prompt 里的 skill 索引，也不再有自研 read_skill 工具。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cloudwego/eino/adk/middlewares/skill"
)

// nativeSkillBackend 实现 github.com/cloudwego/eino/adk/middlewares/skill.Backend。
// 只读取 CustomSkillsDir 下一级子目录里的 SKILL.md；不递归、不读平铺 *.md。
type nativeSkillBackend struct {
	baseDir string
}

func newNativeSkillBackend(baseDir string) *nativeSkillBackend {
	abs, err := filepath.Abs(baseDir)
	if err == nil {
		baseDir = abs
	}
	return &nativeSkillBackend{baseDir: baseDir}
}

// List 返回全部 skill 的 name + description（框架用来渲染工具描述里的 <available_skills>）。
func (b *nativeSkillBackend) List(ctx context.Context) ([]skill.FrontMatter, error) {
	all, err := b.loadAll()
	if err != nil {
		return nil, err
	}
	out := make([]skill.FrontMatter, 0, len(all))
	for _, s := range all {
		out = append(out, s.FrontMatter)
	}
	return out, nil
}

// Get 按 frontmatter 的 name 取单个 skill 全文；只有模型调用 skill(name) 时框架才会走这里。
func (b *nativeSkillBackend) Get(ctx context.Context, name string) (skill.Skill, error) {
	all, err := b.loadAll()
	if err != nil {
		return skill.Skill{}, err
	}
	for _, s := range all {
		if s.Name == name {
			return s, nil
		}
	}
	return skill.Skill{}, fmt.Errorf("skill not found: %s", name)
}

// loadAll 扫描 <baseDir>/<name>/SKILL.md。重复 name（如 hongling-exp-skill 与
// hongling-exp-skill-remote 指向同一 skill）保留第一个，避免 <available_skills> 出现重复项。
func (b *nativeSkillBackend) loadAll() ([]skill.Skill, error) {
	entries, err := os.ReadDir(b.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []skill.Skill
	seen := map[string]bool{}
	for _, e := range entries {
		path := filepath.Join(b.baseDir, e.Name(), "SKILL.md")
		fi, statErr := os.Stat(path) // 跟随符号链接
		if statErr != nil || fi.IsDir() {
			continue
		}
		s, ok := loadSkillFromFile(path)
		if !ok || s.Name == "" || seen[s.Name] {
			continue
		}
		seen[s.Name] = true
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func loadSkillFromFile(path string) (skill.Skill, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return skill.Skill{}, false
	}
	fm, body := splitSkillFrontmatter(string(b))
	if fm.Name == "" {
		fm.Name = filepath.Base(filepath.Dir(path))
	}
	return skill.Skill{
		FrontMatter:   fm,
		Content:       strings.TrimSpace(body),
		BaseDirectory: filepath.Dir(path),
	}, true
}

// splitSkillFrontmatter 解析 SKILL.md 的 YAML frontmatter（只需 name/description/
// context/agent/model 五个字段，用逐行解析规避 YAML 特殊字符差异）。
func splitSkillFrontmatter(data string) (skill.FrontMatter, string) {
	var fm skill.FrontMatter
	data = strings.TrimSpace(data)
	if !strings.HasPrefix(data, "---") {
		return fm, data
	}
	rest := data[len("---"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return fm, data
	}
	head := rest[:end]
	body := rest[end+len("\n---"):]
	for _, line := range strings.Split(head, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "name:"):
			fm.Name = cleanSkillYAMLValue(strings.TrimPrefix(line, "name:"))
		case strings.HasPrefix(line, "description:"):
			fm.Description = cleanSkillYAMLValue(strings.TrimPrefix(line, "description:"))
		case strings.HasPrefix(line, "context:"):
			fm.Context = skill.ContextMode(cleanSkillYAMLValue(strings.TrimPrefix(line, "context:")))
		case strings.HasPrefix(line, "agent:"):
			fm.Agent = cleanSkillYAMLValue(strings.TrimPrefix(line, "agent:"))
		case strings.HasPrefix(line, "model:"):
			fm.Model = cleanSkillYAMLValue(strings.TrimPrefix(line, "model:"))
		}
	}
	return fm, body
}

func cleanSkillYAMLValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = s[1 : len(s)-1]
	}
	return s
}
