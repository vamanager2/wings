package winnode

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// FileLog appends timestamped lines to a file, keeping one previous file (.old) when it
// grows past MaxSize.
type FileLog struct {
	Path    string
	MaxSize int64
	mu      sync.Mutex
}

func (l *FileLog) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if fi, err := os.Stat(l.Path); err == nil && l.MaxSize > 0 && fi.Size() > l.MaxSize {
		_ = os.Remove(l.Path + ".old")
		_ = os.Rename(l.Path, l.Path+".old")
	}
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\r\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}
