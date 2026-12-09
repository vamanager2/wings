package winnode

import (
	"fmt"
	"os"
)

func sprintf(f string, a ...any) string { return fmt.Sprintf(f, a...) }

func mkdirLogs(p Paths) error { return os.MkdirAll(p.Logs(), 0o755) }
