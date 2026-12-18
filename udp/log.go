package udp

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// LogLevel 是日志级别（OBS-03；数值越小越详细）。
type LogLevel int

const (
	LogLevelDebug LogLevel = iota
	LogLevelInfo
	LogLevelWarn
	LogLevelError
)

func (l LogLevel) String() string {
	switch l {
	case LogLevelDebug:
		return "debug"
	case LogLevelInfo:
		return "info"
	case LogLevelWarn:
		return "warn"
	case LogLevelError:
		return "error"
	default:
		return "log"
	}
}

// Logger 是可注入的日志接口（PLAN.md C6/C14：不吞错、不泄漏凭据、可按实例注入）。
//
// 默认实现输出到 stderr；库内部不会打印 connectCode / secret（PLAN.md C15）。
type Logger interface {
	Debugf(format string, args ...interface{})
	Infof(format string, args ...interface{})
	Warnf(format string, args ...interface{})
	Errorf(format string, args ...interface{})
}

// StructuredLogger 是可选的结构化日志扩展接口（OBS-03）：注入的 Logger 若实现它，
// 库内部的事件/配置/包轨迹日志会以字段形式输出；否则退化为 key=value 文本。
type StructuredLogger interface {
	LogStructured(level string, msg string, fields map[string]string)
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
	min LogLevel
}

// NewTextLogger 返回输出到 w 的文本日志器（默认 info 级别）。
func NewTextLogger(w io.Writer) Logger {
	return &textLogger{w: w, min: LogLevelInfo}
}

// NewDebugLogger 返回输出到 w、包含 debug 级别的文本日志器。
func NewDebugLogger(w io.Writer) Logger {
	return &textLogger{w: w, min: LogLevelDebug}
}

// NewTextLoggerLevel 返回指定最低级别的文本日志器。
func NewTextLoggerLevel(w io.Writer, level LogLevel) Logger {
	return &textLogger{w: w, min: level}
}

func (l *textLogger) logf(level LogLevel, format string, args ...interface{}) {
	if l == nil || l.w == nil || level < l.min {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	buf := make([]byte, 0, 256)
	buf = append(buf, time.Now().Format("2006-01-02T15:04:05.000Z07:00")...)
	buf = append(buf, " ["...)
	buf = append(buf, level.String()...)
	buf = append(buf, "] "...)
	buf = append(buf, fmt.Sprintf(format, args...)...)
	buf = append(buf, '\n')
	_, _ = l.w.Write(buf)
}

// LogStructured 实现 StructuredLogger：输出 `msg key=value ...`（字段按 key 排序，便于检索）。
// 与 logf 一样遵守自身最低级别（OBS-03：结构化日志也必须被过滤）。
func (l *textLogger) LogStructured(level string, msg string, fields map[string]string) {
	if l == nil || l.w == nil {
		return
	}
	if parseLogLevel(level) < l.min {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	buf := make([]byte, 0, 256)
	buf = append(buf, time.Now().Format("2006-01-02T15:04:05.000Z07:00")...)
	buf = append(buf, " ["...)
	buf = append(buf, level...)
	buf = append(buf, "] "...)
	buf = append(buf, msg...)
	for _, k := range sortedKeys(fields) {
		buf = append(buf, ' ')
		buf = append(buf, k...)
		buf = append(buf, '=')
		buf = append(buf, fields[k]...)
	}
	buf = append(buf, '\n')
	_, _ = l.w.Write(buf)
}

func (l *textLogger) Debugf(format string, args ...interface{}) {
	l.logf(LogLevelDebug, format, args...)
}
func (l *textLogger) Infof(format string, args ...interface{}) {
	l.logf(LogLevelInfo, format, args...)
}
func (l *textLogger) Warnf(format string, args ...interface{}) {
	l.logf(LogLevelWarn, format, args...)
}
func (l *textLogger) Errorf(format string, args ...interface{}) {
	l.logf(LogLevelError, format, args...)
}

func defaultLogger() Logger {
	return &textLogger{w: os.Stderr, min: LogLevelInfo}
}

// levelFilterLogger 给自定义 Logger 套上最低级别过滤（OBS-03）。
type levelFilterLogger struct {
	next Logger
	min  LogLevel
}

func (f levelFilterLogger) Debugf(format string, args ...interface{}) {
	if f.min <= LogLevelDebug {
		f.next.Debugf(format, args...)
	}
}
func (f levelFilterLogger) Infof(format string, args ...interface{}) {
	if f.min <= LogLevelInfo {
		f.next.Infof(format, args...)
	}
}
func (f levelFilterLogger) Warnf(format string, args ...interface{}) {
	if f.min <= LogLevelWarn {
		f.next.Warnf(format, args...)
	}
}
func (f levelFilterLogger) Errorf(format string, args ...interface{}) {
	f.next.Errorf(format, args...)
}

// LogStructured 在透传给下游 StructuredLogger 之前先按自身最低级别过滤（OBS-03）。
// 早期实现无条件直通，导致 WithLogLevel(Error) 下仍会输出 info 级生效配置与 debug 级包轨迹。
func (f levelFilterLogger) LogStructured(level string, msg string, fields map[string]string) {
	lv := parseLogLevel(level)
	if lv < f.min {
		return
	}
	if sl, ok := f.next.(StructuredLogger); ok {
		sl.LogStructured(level, msg, fields)
		return
	}
	logStructuredFallback(f.next, lv, msg, fields)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatFields(fields map[string]string) string {
	var b strings.Builder
	for _, k := range sortedKeys(fields) {
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(fields[k])
	}
	return b.String()
}

// logWithFields 输出结构化日志：优先 StructuredLogger，否则退化为标准级别方法。
// 事件/配置/包轨迹使用该路径（OBS-03）。
func logWithFields(logger Logger, level LogLevel, msg string, fields map[string]string) {
	if logger == nil {
		return
	}
	if sl, ok := logger.(StructuredLogger); ok {
		sl.LogStructured(level.String(), msg, fields)
		return
	}
	logStructuredFallback(logger, level, msg, fields)
}

func parseLogLevel(level string) LogLevel {
	switch level {
	case LogLevelDebug.String():
		return LogLevelDebug
	case LogLevelWarn.String():
		return LogLevelWarn
	case LogLevelError.String():
		return LogLevelError
	default:
		return LogLevelInfo
	}
}

func logStructuredFallback(logger Logger, level LogLevel, msg string, fields map[string]string) {
	text := msg + formatFields(fields)
	switch level {
	case LogLevelDebug:
		logger.Debugf("%s", text)
	case LogLevelInfo:
		logger.Infof("%s", text)
	case LogLevelWarn:
		logger.Warnf("%s", text)
	default:
		logger.Errorf("%s", text)
	}
}
