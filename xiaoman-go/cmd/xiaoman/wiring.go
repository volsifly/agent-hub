// wiring.go main 包的间接接线（真实实现注入；与 Python 版的延迟导入语义对齐）。
package main

import (
	"os"
	"os/signal"

	"syscall"

	"xiaoman/internal/hookrunner"
	"xiaoman/internal/quotaguard"
)

func signalCaught(sig chan os.Signal) {
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
}

func realHookRunner(metaPath string) int { return hookrunner.Main(metaPath) }

func realQuotaCheck(agent string) (bool, string) { return quotaguard.CheckDispatch(agent) }

func realQuotaRecord(agent, output string) { quotaguard.RecordUsageLimitFailure(agent, output) }
