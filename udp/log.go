package udp

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Logger 是可注入的日志接口（PLAN.md C6/C14：不吞错、不泄漏凭据、可按实例注入）。
//
// 默认实现输出到 stderr；库内部不会打印 connectCode / secret（PLAN.md C15）。
type Logger interface {
	Debugf(format string, args ...interface{})
	Infof(format string, args ...interface{})
	Warnf(format string, args ...interface{})
	Errorf(format string, args ...interface{})
}

type nopLogger struct{}

func (nopLogger) Debugf(string, ...interface{}) {}
func (nopLogger) Infof(string, ...interface{})  {}
func (nopLogger) Warnf(string, ...interface{})  {}
func (nopLogger) Errorf(string, ...interface{}) {}

// NopLogger 返回一个丢弃所有日志的 Logger。
func NopLogger() Logger { return nopLogger{} }

type textLogger struct {
	mu  sync.Mutex
	w   io.Writer
	min logLevel
}

type logLevel int

const (
	logDebug logLevel = iota
	logInfo
	logWarn
	logError
)

func (l logLevel) tag() string {
	switch l {
	case logDebug:
		return "debug"
	case logInfo:
		return "info"
	case logWarn:
		return "warn"
	case logError:
		return "error"
	default:
		return "log"
	}
}

// NewTextLogger 返回输出到 w 的文本日志器（对同一个 w 的写入串行化）。
func NewTextLogger(w io.Writer) Logger {
	return &textLogger{w: w, min: logInfo}
}

// NewDebugLogger 返回输出到 w、包含 debug 级别的文本日志器。
func NewDebugLogger(w io.Writer) Logger {
	return &textLogger{w: w, min: logDebug}
}

func (l *textLogger) logf(level logLevel, format string, args ...interface{}) {
	if l == nil || l.w == nil || level < l.min {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	buf := make([]byte, 0, 256)
	buf = append(buf, time.Now().Format("2006-01-02T15:04:05.000Z07:00")...)
	buf = append(buf, " ["...)
	buf = append(buf, level.tag()...)
	buf = append(buf, "] "...)
	buf = append(buf, fmt.Sprintf(format, args...)...)
	buf = append(buf, '\n')
	_, _ = l.w.Write(buf)
}

func (l *textLogger) Debugf(format string, args ...interface{}) { l.logf(logDebug, format, args...) }
func (l *textLogger) Infof(format string, args ...interface{})  { l.logf(logInfo, format, args...) }
func (l *textLogger) Warnf(format string, args ...interface{})  { l.logf(logWarn, format, args...) }
func (l *textLogger) Errorf(format string, args ...interface{}) { l.logf(logError, format, args...) }

func defaultLogger() Logger {
	return &textLogger{w: os.Stderr, min: logInfo}
}
