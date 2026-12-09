package hatest

import (
	"strings"
	"sync"
	"testing"

	log "github.com/sirupsen/logrus"
)

// ErrorLogs records the standard logger's error-level entries.
type ErrorLogs struct {
	mu    sync.Mutex
	lines []string
}

// CaptureErrors records the standard logger's error-level entries until the
// test ends.
func CaptureErrors(t testing.TB) *ErrorLogs {
	t.Helper()
	l := &ErrorLogs{}
	logger := log.StandardLogger()
	logger.AddHook(l)
	t.Cleanup(func() {
		hooks := make(log.LevelHooks)
		for level, hs := range logger.Hooks {
			for _, h := range hs {
				if h != l {
					hooks[level] = append(hooks[level], h)
				}
			}
		}
		logger.ReplaceHooks(hooks)
	})
	return l
}

// Levels implements logrus.Hook.
func (l *ErrorLogs) Levels() []log.Level { return []log.Level{log.ErrorLevel} }

// Fire implements logrus.Hook.
func (l *ErrorLogs) Fire(e *log.Entry) error {
	line, err := e.String()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	return err
}

// Lines returns the recorded entries as formatted lines.
func (l *ErrorLogs) Lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// Has reports whether a recorded line contains every one of parts.
func (l *ErrorLogs) Has(parts ...string) bool {
	for _, line := range l.Lines() {
		found := true
		for _, p := range parts {
			found = found && strings.Contains(line, p)
		}
		if found {
			return true
		}
	}
	return false
}
