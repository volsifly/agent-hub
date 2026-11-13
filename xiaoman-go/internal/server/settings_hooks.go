// settings_hooks.go server 包对 settings 包的少量桥接（agent 开关保存）。
package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xiaoman/internal/config"
	"xiaoman/internal/settings"
)

// settingsSaveAgents 保存单个 agent 开关（对应 admin.agent_update → settings.save）。
func settingsSaveAgents(name string, enabled bool) map[string]string {
	return settings.Save(map[string]any{"agents": map[string]any{name: enabled}})
}

func execLookPath(bin string) bool {
	if strings.ContainsRune(bin, os.PathSeparator) {
		_, err := os.Stat(bin)
		return err == nil
	}
	_, err := configPathLookup(bin)
	return err == nil
}

// configPathLookup 在 PATH 中查找可执行文件。
func configPathLookup(bin string) (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, bin)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("not found")
}

var _ = config.Load
