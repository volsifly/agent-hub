// verify.go 工具清单可复核导出：供 `xiaoman tools-list` 子命令与部署验收使用。
package dispatcher

import (
	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// RegisteredToolNames 返回调度员本轮实际注册给 LLM 的全部工具名。
//
// 它直接调用 buildTools（与 Handle 每轮构造 ReAct Agent 用的是同一个函数），
// 因此反映的是 dispatcher 工具清单本身，而不是某个 handler 或测试用例是否存在。
// 使用内存 SQLite、不执行任何工具、不触碰生产数据，只读地复现一次工具构造。
//
// 验收姿势：重建 bin/xiaoman 后运行 `xiaoman tools-list`；若输出包含
// file_read / file_write / file_append / list_dir，即证明该二进制的 dispatcher
// 工具清单确实注册了这四个文件工具（重启后 Handle 每轮拿到的就是这份清单）。
func RegisteredToolNames() ([]string, error) {
	cfg := config.Load()
	memoryDB, err := db.Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer memoryDB.Close()
	d := &Dispatcher{cfg: cfg, database: memoryDB, selfExe: selfExecutable()}
	_, names := d.buildTools(HandleRequest{SessionID: "tools-list-verify"})
	return names, nil
}
