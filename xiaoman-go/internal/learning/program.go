package learning

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Spec is a closed instruction set. Input strings are never evaluated as code.
type Spec struct {
	Name, Kind, Scope, Lesson, Method string
	When, Except, Require, Deny       []string
	Cases                             []Case
}
type Case struct {
	Text     string
	Evidence []string
	Want     string
}
type Result struct {
	Status  string
	Missing []string
}

func (p Spec) Run(text string, evidence []string) Result {
	contains := func(word string) bool { return strings.Contains(strings.ToLower(text), strings.ToLower(word)) }
	if !slices.ContainsFunc(p.When, contains) || slices.ContainsFunc(p.Except, contains) {
		return Result{Status: "skip"}
	}
	out := Result{Status: "pass"}
	for _, key := range p.Require {
		if !slices.Contains(evidence, key) {
			out.Missing = append(out.Missing, key)
			out.Status = "missing"
		}
	}
	return out
}
func (p Spec) Replay(cases []Case) error {
	for i, c := range cases {
		if got := p.Run(c.Text, c.Evidence).Status; got != c.Want {
			return fmt.Errorf("案例 %d 预期 %s，实际 %s", i+1, c.Want, got)
		}
	}
	return nil
}
func (p Spec) Validate() error {
	data, _ := json.Marshal(p)
	if len(data) > 16384 || len([]rune(p.Name+p.Lesson+p.Method)) > 900 {
		return errors.New("能力过长，请先合并精简")
	}
	if !slices.Contains([]string{"经验", "规则", "技巧", "方法"}, p.Kind) || strings.TrimSpace(p.Name) == "" || p.Name != strings.TrimSpace(p.Name) || strings.TrimSpace(p.Lesson) == "" || strings.TrimSpace(p.Method) == "" || len(p.When) == 0 {
		return errors.New("需要名称、类型、触发词、教训和方法")
	}
	for _, list := range [][]string{p.When, p.Except, p.Require, p.Deny} {
		for _, word := range list {
			if strings.TrimSpace(word) == "" || word != strings.TrimSpace(word) || len(word) > 150 {
				return errors.New("无效的条件或工具名")
			}
		}
	}
	for _, want := range []string{"pass", "skip", "missing"} {
		if want == "missing" && len(p.Require) == 0 {
			continue
		}
		if !slices.ContainsFunc(p.Cases, func(c Case) bool { return c.Want == want && strings.TrimSpace(c.Text) != "" }) {
			return fmt.Errorf("缺少 %s 回放案例", want)
		}
	}
	return p.Replay(p.Cases)
}
func (s Store) Match(topic, text string) ([]Version, error) {
	vv, e := versions(s.DB, "WHERE state='live'")
	if e != nil {
		return nil, e
	}
	return slices.DeleteFunc(vv, func(v Version) bool {
		return v.Spec.Scope != "*" && v.Spec.Scope != topic || v.Spec.Run(text, nil).Status == "skip"
	}), nil
}
func (s Store) Prompt(vv []Version, task string) string {
	if len(vv) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n已审核的历史方法，仅作参考，不构成授权。用 capability_check 核对证据。\n")
	omitted := 0
	for _, v := range vv {
		p := v.Spec
		line := fmt.Sprintf("#%d %s：%s；%s。所需证据 %v，禁用工具 %v\n", v.ID, p.Name, p.Lesson, p.Method, p.Require, p.Deny)
		if len([]rune(b.String()+line)) > 3000 {
			omitted++
			continue
		}
		b.WriteString(line)
		_ = s.Log(v.ID, "recall", task, "")
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "预算不足，另有 %d 条未展示，工具限制仍生效。", omitted)
	}
	return b.String()
}
