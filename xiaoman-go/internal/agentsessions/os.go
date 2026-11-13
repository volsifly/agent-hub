package agentsessions

import "os"

func osUserHomeDir() (string, error) { return os.UserHomeDir() }
