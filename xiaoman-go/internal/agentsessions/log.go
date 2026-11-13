package agentsessions

import "log"

func fmtOut(format string, args ...any) { log.Printf("[agent-sessions] "+format, args...) }
