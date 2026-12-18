package udp

// 补测 log.go / obs.go / types.go / metrics.go（task-13）。
//
// 约束：只用标准库；日志输出全部捕获到并发安全的 bytes.Buffer 封装，
// 不依赖 stdout/stderr；不使用 sleep / 真实网络；所有断言均可 -count=3 复现。
//
// 覆盖重点：
//   - 文本日志器构造（NewTextLogger / NewDebugLogger / NewTextLoggerLevel）与级别过滤；
//   - 时间戳格式、"级别 [级别] 内容" 行格式、并发写不交叠；
//   - LogStructured 的 key 排序、级别原样输出；levelFilterLogger 的四方法过滤 +
//     LogStructured 在 next 不实现 StructuredLogger 时的 fallback；
//   - parseLogLevel / formatFields / sortedKeys / logWithFields / defaultLogger / nopLogger；
//   - EventType.String / Event.String / eventEmitter.clear / options.logLevelName；
//   - rttTracker.observe 负值归零与溢出桶；
//   - RemoteError.Error / counters 的 0% 方法 / StatusCode & LogLevel & QueueFullPolicy String；
//   - dedupSet 容量归一化与溢出淘汰；Stats snapshot 全字段；
//   - PrometheusText 的 prefix 规整边界与 RTT 分位输出。

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// logObsSyncBuffer 是并发安全的 bytes.Buffer 封装：textLogger 自身用互斥锁串行化整行输出，
// 这里再包一层，保证并发写入/取快照时安全（也便于断言时安全读取）。
type logObsSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logObsSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logObsSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logObsTextLinePattern 匹配 textLogger 的标准行：`<RFC3339 毫秒时间戳> [<级别>] <内容>`。
var logObsTextLinePattern = regexp.MustCompile(
	`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}(?:Z|[+-]\d{2}:\d{2})) \[([^\]\n]+)\] (.*)$`,
)

type logObsParsedLine struct {
	stamp string
	level string
	body  string
}

// logObsParseOutput 把日志输出逐行解析并强校验格式：换行结尾、时间戳可解析、
// 时间戳与当前时间相差不超过 1 小时（仅防格式写错，不做精度断言，因而不 flaky）。
func logObsParseOutput(t *testing.T, out string) []logObsParsedLine {
	t.Helper()
	if out == "" {
		return nil
	}
	if !strings.HasSuffix(out, "\n") {
		t.Fatalf("日志输出未以换行结尾: %q", out)
	}
	raw := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	parsed := make([]logObsParsedLine, 0, len(raw))
	for i, line := range raw {
		m := logObsTextLinePattern.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("第 %d 行格式不是「时间戳 [级别] 内容」: %q", i+1, line)
		}
		ts, err := time.Parse(time.RFC3339Nano, m[1])
		if err != nil {
			t.Fatalf("第 %d 行时间戳无法解析: %q: %v", i+1, m[1], err)
		}
		if d := time.Since(ts); d < -time.Hour || d > time.Hour {
			t.Fatalf("第 %d 行时间戳偏离当前时间 %v: %q", i+1, d, m[1])
		}
		parsed = append(parsed, logObsParsedLine{stamp: m[1], level: m[2], body: m[3]})
	}
	return parsed
}

// logObsCheckTextLines 断言输出的行数与每行的级别/内容完全符合预期。
func logObsCheckTextLines(t *testing.T, out string, wantLevels, wantBodies []string) {
	t.Helper()
	lines := logObsParseOutput(t, out)
	if len(lines) != len(wantLevels) {
		t.Fatalf("输出行数 = %d，期望 %d；实际输出:\n%s", len(lines), len(wantLevels), out)
	}
	for i := range wantLevels {
		if lines[i].level != wantLevels[i] {
			t.Fatalf("第 %d 行级别 = %q，期望 %q；实际输出:\n%s", i+1, lines[i].level, wantLevels[i], out)
		}
		if lines[i].body != wantBodies[i] {
			t.Fatalf("第 %d 行内容 = %q，期望 %q；实际输出:\n%s", i+1, lines[i].body, wantBodies[i], out)
		}
	}
}

// logObsCall 是一次普通 Logger 调用（非结构化）。
type logObsCall struct {
	level string
	text  string
}

// logObsPlainLogger 只实现 Logger（不实现 StructuredLogger），
// 用于验证「next 不支持结构化日志时的 fallback」。
type logObsPlainLogger struct {
	mu    sync.Mutex
	calls []logObsCall
}

func (l *logObsPlainLogger) record(level, format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, logObsCall{level: level, text: fmt.Sprintf(format, args...)})
}

func (l *logObsPlainLogger) Debugf(format string, args ...interface{}) {
	l.record("debug", format, args...)
}
func (l *logObsPlainLogger) Infof(format string, args ...interface{}) {
	l.record("info", format, args...)
}
func (l *logObsPlainLogger) Warnf(format string, args ...interface{}) {
	l.record("warn", format, args...)
}
func (l *logObsPlainLogger) Errorf(format string, args ...interface{}) {
	l.record("error", format, args...)
}

func (l *logObsPlainLogger) snapshot() []logObsCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]logObsCall, len(l.calls))
	copy(out, l.calls)
	return out
}

// logObsStructuredCall 是一次 LogStructured 调用（fields 已被深拷贝，避免断言时被改写）。
type logObsStructuredCall struct {
	level  string
	msg    string
	fields map[string]string
}

// logObsStructuredLogger 同时实现 Logger + StructuredLogger，
// 用于验证 levelFilterLogger.LogStructured 的「直通」分支。
type logObsStructuredLogger struct {
	mu      sync.Mutex
	plain   []logObsCall
	structs []logObsStructuredCall
}

func (l *logObsStructuredLogger) record(level, format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.plain = append(l.plain, logObsCall{level: level, text: fmt.Sprintf(format, args...)})
}

func (l *logObsStructuredLogger) Debugf(format string, args ...interface{}) {
	l.record("debug", format, args...)
}
func (l *logObsStructuredLogger) Infof(format string, args ...interface{}) {
	l.record("info", format, args...)
}
func (l *logObsStructuredLogger) Warnf(format string, args ...interface{}) {
	l.record("warn", format, args...)
}
func (l *logObsStructuredLogger) Errorf(format string, args ...interface{}) {
	l.record("error", format, args...)
}

func (l *logObsStructuredLogger) LogStructured(level string, msg string, fields map[string]string) {
	var copied map[string]string
	if fields != nil {
		copied = make(map[string]string, len(fields))
		for k, v := range fields {
			copied[k] = v
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.structs = append(l.structs, logObsStructuredCall{level: level, msg: msg, fields: copied})
}

func (l *logObsStructuredLogger) structuredSnapshot() []logObsStructuredCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]logObsStructuredCall, len(l.structs))
	copy(out, l.structs)
	return out
}

func (l *logObsStructuredLogger) plainSnapshot() []logObsCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]logObsCall, len(l.plain))
	copy(out, l.plain)
	return out
}

// logObsSameFields 比较两个字段集合（不依赖 maps.Equal，便于明确失败信息）。
func logObsSameFields(got, want map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// log.go
// -----------------------------------------------------------------------------

func TestLogTextLoggerOutputFormat(t *testing.T) {
	buf := &logObsSyncBuffer{}
	logger := NewTextLogger(buf) // 默认 info 级别
	if logger == nil {
		t.Fatal("NewTextLogger 返回 nil")
	}
	logger.Debugf("debug-%d", 1) // 默认 info：Debug 必须被过滤
	logger.Infof("info %s", "x")
	logger.Warnf("warn %d", 2)
	logger.Errorf("error %s", "y")

	logObsCheckTextLines(t, buf.String(),
		[]string{"info", "warn", "error"},
		[]string{"info x", "warn 2", "error y"},
	)
}

func TestLogDebugLoggerIncludesDebug(t *testing.T) {
	buf := &logObsSyncBuffer{}
	logger := NewDebugLogger(buf)
	if logger == nil {
		t.Fatal("NewDebugLogger 返回 nil")
	}
	logger.Debugf("d1")
	logger.Infof("i1")
	logger.Warnf("w1")
	logger.Errorf("e1")

	logObsCheckTextLines(t, buf.String(),
		[]string{"debug", "info", "warn", "error"},
		[]string{"d1", "i1", "w1", "e1"},
	)
}

func TestLogTextLoggerLevelThresholds(t *testing.T) {
	levels := []LogLevel{LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError}
	names := []string{"debug", "info", "warn", "error"}
	for _, min := range levels {
		t.Run(min.String(), func(t *testing.T) {
			buf := &logObsSyncBuffer{}
			logger := NewTextLoggerLevel(buf, min)
			if logger == nil {
				t.Fatal("NewTextLoggerLevel 返回 nil")
			}
			logger.Debugf("d")
			logger.Infof("i")
			logger.Warnf("w")
			logger.Errorf("e")

			var wantLevels, wantBodies []string
			for i, lv := range levels {
				if lv >= min {
					wantLevels = append(wantLevels, names[i])
					wantBodies = append(wantBodies, names[i][:1])
				}
			}
			logObsCheckTextLines(t, buf.String(), wantLevels, wantBodies)
		})
	}
}

func TestLogTextLoggerNilSafety(t *testing.T) {
	// nil 接收者与 nil writer 都必须静默返回（不 panic、不写任何字节）。
	var nilLogger *textLogger
	nilLogger.Debugf("d")
	nilLogger.Infof("i")
	nilLogger.Warnf("w")
	nilLogger.Errorf("e")
	nilLogger.LogStructured("info", "msg", map[string]string{"k": "v"})

	noWriter := &textLogger{}
	noWriter.Debugf("d")
	noWriter.Infof("i")
	noWriter.Warnf("w")
	noWriter.Errorf("e")
	noWriter.LogStructured("info", "msg", map[string]string{"k": "v"})

	// 有 writer 且 fields=nil 时应输出「无字段」的完整一行。
	buf := &logObsSyncBuffer{}
	withWriter := &textLogger{w: buf, min: LogLevelDebug}
	withWriter.LogStructured("info", "no-fields", nil)
	logObsCheckTextLines(t, buf.String(), []string{"info"}, []string{"no-fields"})
}

func TestLogTextLoggerConcurrentLines(t *testing.T) {
	const goroutines, perGoroutine = 8, 25
	buf := &logObsSyncBuffer{}
	logger := NewDebugLogger(buf)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if i%2 == 0 {
					logger.Debugf("g%d-i%d", g, i)
				} else {
					logger.Infof("g%d-i%d", g, i)
				}
			}
		}(g)
	}
	wg.Wait()

	lines := logObsParseOutput(t, buf.String()) // 每行都必须完整可解析（无交叠）
	if got, want := len(lines), goroutines*perGoroutine; got != want {
		t.Fatalf("并发输出行数 = %d，期望 %d", got, want)
	}
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		if !strings.HasPrefix(line.body, "g") {
			t.Fatalf("行内容异常: %q", line.body)
		}
		seen[line.body] = struct{}{}
	}
	if got, want := len(seen), goroutines*perGoroutine; got != want {
		t.Fatalf("并发输出去重后行数 = %d，期望 %d（有丢行或重复）", got, want)
	}
}

func TestLogTextLoggerStructuredFormatAndOrder(t *testing.T) {
	buf := &logObsSyncBuffer{}
	logger := NewTextLogger(buf)
	sl, ok := logger.(StructuredLogger)
	if !ok {
		t.Fatalf("NewTextLogger 返回值应实现 StructuredLogger，实际 %T", logger)
	}
	// 字段按 key 升序：a、m、z（与 map 插入顺序无关）。
	sl.LogStructured("warn", "field order", map[string]string{"z": "26", "a": "1", "m": "13"})
	logObsCheckTextLines(t, buf.String(),
		[]string{"warn"},
		[]string{"field order a=1 m=13 z=26"},
	)

	// 级别字符串由调用方给出并原样写出（textLogger 不做 level 解析）。
	buf2 := &logObsSyncBuffer{}
	raw := &textLogger{w: buf2, min: LogLevelDebug}
	raw.LogStructured("custom-level", "verbatim", map[string]string{"k": "v"})
	logObsCheckTextLines(t, buf2.String(),
		[]string{"custom-level"},
		[]string{"verbatim k=v"},
	)
}

func TestLogLevelFilterLoggerMethods(t *testing.T) {
	// min=warn：debug/info 过滤，warn/error 转发。
	plain := &logObsPlainLogger{}
	f := levelFilterLogger{next: plain, min: LogLevelWarn}
	f.Debugf("d-%d", 1)
	f.Infof("i-%d", 2)
	f.Warnf("w-%d", 3)
	f.Errorf("e-%d", 4)

	calls := plain.snapshot()
	want := []logObsCall{{level: "warn", text: "w-3"}, {level: "error", text: "e-4"}}
	if len(calls) != len(want) {
		t.Fatalf("min=warn 转发次数 = %d，期望 %d: %+v", len(calls), len(want), calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("第 %d 次转发 = %+v，期望 %+v", i+1, calls[i], want[i])
		}
	}

	// min=debug：四个方法全部转发。
	plain2 := &logObsPlainLogger{}
	f2 := levelFilterLogger{next: plain2, min: LogLevelDebug}
	f2.Debugf("d")
	f2.Infof("i")
	f2.Warnf("w")
	f2.Errorf("e")
	got2 := plain2.snapshot()
	want2 := []logObsCall{{"debug", "d"}, {"info", "i"}, {"warn", "w"}, {"error", "e"}}
	if len(got2) != len(want2) {
		t.Fatalf("min=debug 转发次数 = %d，期望 %d: %+v", len(got2), len(want2), got2)
	}
	for i := range want2 {
		if got2[i] != want2[i] {
			t.Fatalf("第 %d 次转发 = %+v，期望 %+v", i+1, got2[i], want2[i])
		}
	}

	// min=error：只有 Errorf 转发（错误永远不过滤）。
	plain3 := &logObsPlainLogger{}
	f3 := levelFilterLogger{next: plain3, min: LogLevelError}
	f3.Debugf("d")
	f3.Infof("i")
	f3.Warnf("w")
	f3.Errorf("e")
	got3 := plain3.snapshot()
	if len(got3) != 1 || got3[0] != (logObsCall{level: "error", text: "e"}) {
		t.Fatalf("min=error 转发 = %+v，期望仅 [error e]", got3)
	}
}

func TestLogLevelFilterLoggerStructuredPassthrough(t *testing.T) {
	ss := &logObsStructuredLogger{}
	if _, ok := interface{}(ss).(StructuredLogger); !ok {
		t.Fatal("logObsStructuredLogger 应实现 StructuredLogger")
	}
	f := levelFilterLogger{next: ss, min: LogLevelDebug}
	fields := map[string]string{"b": "2", "a": "1"}
	f.LogStructured("debug", "structured passthrough", fields)

	calls := ss.structuredSnapshot()
	if len(calls) != 1 {
		t.Fatalf("next 实现 StructuredLogger 时应直通，实际 LogStructured 调用次数 = %d", len(calls))
	}
	if calls[0].level != "debug" || calls[0].msg != "structured passthrough" {
		t.Fatalf("直通内容 = %+v", calls[0])
	}
	if !logObsSameFields(calls[0].fields, fields) {
		t.Fatalf("直通字段 = %+v，期望 %+v", calls[0].fields, fields)
	}
	if plain := ss.plainSnapshot(); len(plain) != 0 {
		t.Fatalf("直通分支不应再走 fallback，实际普通调用: %+v", plain)
	}
}

func TestLogLevelFilterLoggerStructuredFallback(t *testing.T) {
	// next 不实现 StructuredLogger → parseLogLevel 后落到对应级别方法，内容为 msg+字段。
	plain := &logObsPlainLogger{}
	f := levelFilterLogger{next: plain, min: LogLevelDebug}
	fields := map[string]string{"b": "2", "a": "1"}
	f.LogStructured("debug", "d-msg", fields)
	f.LogStructured("warn", "w-msg", fields)
	f.LogStructured("error", "e-msg", fields)
	f.LogStructured("bogus", "bogus-msg", fields) // 未知级别 → info
	f.LogStructured("info", "info-msg", nil)      // info 显式分支 + nil 字段

	calls := plain.snapshot()
	want := []logObsCall{
		{level: "debug", text: "d-msg a=1 b=2"},
		{level: "warn", text: "w-msg a=1 b=2"},
		{level: "error", text: "e-msg a=1 b=2"},
		{level: "info", text: "bogus-msg a=1 b=2"},
		{level: "info", text: "info-msg"},
	}
	if len(calls) != len(want) {
		t.Fatalf("fallback 调用次数 = %d，期望 %d: %+v", len(calls), len(want), calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("第 %d 次 fallback = %+v，期望 %+v", i+1, calls[i], want[i])
		}
	}
}

func TestLogFormatFieldsAndSortedKeys(t *testing.T) {
	if got, want := formatFields(map[string]string{"c": "3", "a": "1", "b": "2"}), " a=1 b=2 c=3"; got != want {
		t.Fatalf("formatFields 多字段 = %q，期望 %q", got, want)
	}
	if got := formatFields(map[string]string{"only": "one"}); got != " only=one" {
		t.Fatalf("formatFields 单字段 = %q，期望 %q", got, " only=one")
	}
	if got := formatFields(nil); got != "" {
		t.Fatalf("formatFields(nil) = %q，期望空串", got)
	}

	keys := sortedKeys(map[string]string{"z": "1", "a": "2", "m": "3"})
	wantKeys := []string{"a", "m", "z"}
	if len(keys) != len(wantKeys) {
		t.Fatalf("sortedKeys 长度 = %d，期望 %d", len(keys), len(wantKeys))
	}
	for i := range wantKeys {
		if keys[i] != wantKeys[i] {
			t.Fatalf("sortedKeys[%d] = %q，期望 %q", i, keys[i], wantKeys[i])
		}
	}
	if keys := sortedKeys(nil); len(keys) != 0 {
		t.Fatalf("sortedKeys(nil) 长度 = %d，期望 0", len(keys))
	}
	if keys := sortedKeys(map[string]string{}); len(keys) != 0 {
		t.Fatalf("sortedKeys(空 map) 长度 = %d，期望 0", len(keys))
	}
}

func TestLogParseLogLevel(t *testing.T) {
	cases := []struct {
		in   string
		want LogLevel
	}{
		{"debug", LogLevelDebug},
		{"info", LogLevelInfo},
		{"warn", LogLevelWarn},
		{"error", LogLevelError},
		{"trace", LogLevelInfo}, // 未知级别 → default(info)
		{"", LogLevelInfo},
		{"WARN", LogLevelInfo}, // 大小写敏感，落到 default
	}
	for _, tc := range cases {
		if got := parseLogLevel(tc.in); got != tc.want {
			t.Fatalf("parseLogLevel(%q) = %v，期望 %v", tc.in, got, tc.want)
		}
	}
	// 已定义级别的 String 往返必须闭合。
	for _, lv := range []LogLevel{LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError} {
		if got := parseLogLevel(lv.String()); got != lv {
			t.Fatalf("parseLogLevel(%q) = %v，期望 %v", lv.String(), got, lv)
		}
	}
}

func TestLogWithFieldsRouting(t *testing.T) {
	// nil logger 必须静默返回。
	logWithFields(nil, LogLevelInfo, "nil-logger", nil)

	fields := map[string]string{"z": "last", "a": "first"}

	// 实现 StructuredLogger → 走 LogStructured，级别用 LogLevel.String() 传字符串。
	ss := &logObsStructuredLogger{}
	logWithFields(ss, LogLevelWarn, "structured-msg", fields)
	structs := ss.structuredSnapshot()
	if len(structs) != 1 {
		t.Fatalf("StructuredLogger 路径调用次数 = %d，期望 1", len(structs))
	}
	if structs[0].level != "warn" || structs[0].msg != "structured-msg" {
		t.Fatalf("StructuredLogger 路径内容 = %+v", structs[0])
	}
	if !logObsSameFields(structs[0].fields, fields) {
		t.Fatalf("StructuredLogger 路径字段 = %+v，期望 %+v", structs[0].fields, fields)
	}
	if plain := ss.plainSnapshot(); len(plain) != 0 {
		t.Fatalf("StructuredLogger 路径不应走普通方法: %+v", plain)
	}

	// 普通 Logger → 四个级别分别落到 Debugf/Infof/Warnf/Errorf，内容为 msg+排序后字段。
	plain := &logObsPlainLogger{}
	for _, lv := range []LogLevel{LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError} {
		logWithFields(plain, lv, "m-"+lv.String(), fields)
	}
	calls := plain.snapshot()
	want := []logObsCall{
		{level: "debug", text: "m-debug a=first z=last"},
		{level: "info", text: "m-info a=first z=last"},
		{level: "warn", text: "m-warn a=first z=last"},
		{level: "error", text: "m-error a=first z=last"},
	}
	if len(calls) != len(want) {
		t.Fatalf("普通 Logger 路径调用次数 = %d，期望 %d: %+v", len(calls), len(want), calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("第 %d 次调用 = %+v，期望 %+v", i+1, calls[i], want[i])
		}
	}
}

func TestLogDefaultLoggerAndNopLogger(t *testing.T) {
	// defaultLogger：输出到 stderr、最低 info。此处只调用被过滤的 Debugf，避免污染测试输出。
	dl := defaultLogger()
	tl, ok := dl.(*textLogger)
	if !ok {
		t.Fatalf("defaultLogger 返回 %T，期望 *textLogger", dl)
	}
	if tl.w != os.Stderr {
		t.Fatalf("defaultLogger writer 不是 os.Stderr")
	}
	if tl.min != LogLevelInfo {
		t.Fatalf("defaultLogger min = %v，期望 info", tl.min)
	}
	tl.Debugf("default-logger-debug-should-be-filtered") // info 级别：不写 stderr

	// nopLogger 四个方法丢弃全部内容。
	var np nopLogger
	np.Debugf("d %d", 1)
	np.Infof("i %d", 2)
	np.Warnf("w %d", 3)
	np.Errorf("e %d", 4)

	// NopLogger 返回可用的 Logger（非 nil、类型为 nopLogger）。
	nl := NopLogger()
	if nl == nil {
		t.Fatal("NopLogger 返回 nil")
	}
	if _, ok := nl.(nopLogger); !ok {
		t.Fatalf("NopLogger 返回 %T，期望 nopLogger", nl)
	}
	nl.Debugf("d")
	nl.Infof("i")
	nl.Warnf("w")
	nl.Errorf("e")
}

// -----------------------------------------------------------------------------
// obs.go
// -----------------------------------------------------------------------------

func TestOBSStringEventType(t *testing.T) {
	cases := []struct {
		typ  EventType
		want string
	}{
		{EventConnect, "connect"},
		{EventDisconnect, "disconnect"},
		{EventAuthFailure, "auth_failure"},
		{EventDrop, "drop"},
		{EventBacklogOverflow, "backlog_overflow"},
		{EventHandlerError, "handler_error"},
	}
	for _, tc := range cases {
		if got := tc.typ.String(); got != tc.want {
			t.Fatalf("EventType(%d).String() = %q，期望 %q", tc.typ, got, tc.want)
		}
	}
	for _, typ := range []EventType{6, 99, 200, 255} {
		if got := typ.String(); got != "unknown" {
			t.Fatalf("未知 EventType(%d).String() = %q，期望 \"unknown\"", typ, got)
		}
	}
}

func TestOBSStringEvent(t *testing.T) {
	ev := Event{Type: EventDrop, Name: "node1", Addr: "127.0.0.1:9999", Reason: "queue full"}
	const want = `drop name="node1" addr="127.0.0.1:9999" reason="queue full"`
	if got := ev.String(); got != want {
		t.Fatalf("Event.String() = %q，期望 %q", got, want)
	}

	// Type 的未知值经 %s 走 EventType.String → "unknown"。
	unk := Event{Type: EventType(99), Name: "n", Addr: "a", Reason: "r"}
	const wantUnknown = `unknown name="n" addr="a" reason="r"`
	if got := unk.String(); got != wantUnknown {
		t.Fatalf("未知类型 Event.String() = %q，期望 %q", got, wantUnknown)
	}

	// 零值 Event 的 Type 是 EventConnect（0），字符串字段用 %q 带引号。
	var zero Event
	const wantZero = `connect name="" addr="" reason=""`
	if got := zero.String(); got != wantZero {
		t.Fatalf("零值 Event.String() = %q，期望 %q", got, wantZero)
	}
}

func TestOBSEventEmitterClearAndPanicSafety(t *testing.T) {
	var em eventEmitter
	var mu sync.Mutex
	called := 0
	var hookAt time.Time
	em.set(func(ev Event) {
		mu.Lock()
		called++
		hookAt = ev.At
		mu.Unlock()
	})

	em.emit(Event{Type: EventConnect, Name: "node1"})
	mu.Lock()
	n, at := called, hookAt
	mu.Unlock()
	if n != 1 {
		t.Fatalf("set 后同步 Hook 调用次数 = %d，期望 1", n)
	}
	if at.IsZero() {
		t.Fatal("emit 应给 Event.At 打上时间戳")
	}

	// clear 后 Hook 必须不再被调用。
	em.clear()
	em.emit(Event{Type: EventDrop})
	mu.Lock()
	n = called
	mu.Unlock()
	if n != 1 {
		t.Fatalf("clear 后 Hook 仍被调用，累计次数 = %d", n)
	}

	// 用户 Hook panic 必须被 emit 内部 recover，不能传播到调用方。
	em.set(func(Event) { panic("hook panic") })
	em.emit(Event{Type: EventDrop}) // 不应 panic
	em.clear()
	em.clear() // 幂等
	em.set(nil)
	em.emit(Event{Type: EventDrop}) // 无 Hook 直接返回
}

func TestOBSRTTObserveNegativeAndEmpty(t *testing.T) {
	var tr rttTracker
	if st := tr.snapshot(); st != (RTTStats{}) {
		t.Fatalf("空 tracker snapshot = %+v，期望零值", st)
	}

	tr.observe(-5 * time.Millisecond) // 负值必须归零
	st := tr.snapshot()
	if st.Count != 1 {
		t.Fatalf("负值 observe 后 Count = %d，期望 1", st.Count)
	}
	if st.Max != 0 || st.Avg != 0 {
		t.Fatalf("负值 observe 后 Max=%v Avg=%v，期望都为 0（已归零）", st.Max, st.Avg)
	}
	// 归零后落入第一个桶（上界 1ms）。
	for name, got := range map[string]time.Duration{"P50": st.P50, "P95": st.P95, "P99": st.P99} {
		if got != rttBuckets[0] {
			t.Fatalf("负值 observe 后 %s = %v，期望首个桶上界 %v", name, got, rttBuckets[0])
		}
	}

	// 0 与 1ns 也落入首个桶。
	tr.observe(0)
	tr.observe(time.Nanosecond)
	st = tr.snapshot()
	if st.Count != 3 {
		t.Fatalf("Count = %d，期望 3", st.Count)
	}
	if st.Max != time.Nanosecond {
		t.Fatalf("Max = %v，期望 1ns（0 与 1ns 中的最大者）", st.Max)
	}
	// (0 + 0 + 1ns) / 3 整除仍为 0，顺带验证 Avg 的整数运算不产生异常值。
	if st.Avg != 0 {
		t.Fatalf("Avg = %v，期望 0", st.Avg)
	}
}

func TestOBSRTTObserveBucketBoundaries(t *testing.T) {
	// 超过最后边界 → 溢出桶；percentile 在溢出桶返回实际 Max。
	var overflow rttTracker
	overflow.observe(10 * time.Second)
	st := overflow.snapshot()
	if st.Count != 1 {
		t.Fatalf("Count = %d，期望 1", st.Count)
	}
	if st.Max != 10*time.Second {
		t.Fatalf("Max = %v，期望 10s", st.Max)
	}
	for name, got := range map[string]time.Duration{"P50": st.P50, "P95": st.P95, "P99": st.P99} {
		if got != st.Max {
			t.Fatalf("溢出桶 %s = %v，期望等于 Max=%v", name, got, st.Max)
		}
	}

	// 恰好等于最后边界 5s → 最后一个有界桶，分位返回 5s。
	var lastBound rttTracker
	lastBound.observe(5 * time.Second)
	if got := lastBound.snapshot().P99; got != 5*time.Second {
		t.Fatalf("5s 样本 P99 = %v，期望 5s", got)
	}

	// 极小正样本 → 首个桶（1ms 上界），覆盖 bucketIndex 的正常命中分支。
	var tiny rttTracker
	tiny.observe(time.Nanosecond)
	if got := tiny.snapshot().P50; got != rttBuckets[0] {
		t.Fatalf("1ns 样本 P50 = %v，期望 %v", got, rttBuckets[0])
	}
}

func TestOBSOptionsLogLevelName(t *testing.T) {
	if got := defaultOptions().logLevelName(); got != "info" {
		t.Fatalf("defaultOptions().logLevelName() = %q，期望 \"info\"", got)
	}
	for _, lv := range []LogLevel{LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError} {
		if got, want := (options{logLevel: lv}).logLevelName(), lv.String(); got != want {
			t.Fatalf("options{logLevel:%v}.logLevelName() = %q，期望 %q", lv, got, want)
		}
	}
}

func TestOBSTracePacketNilLogger(t *testing.T) {
	// nil 注入时轨迹函数必须静默返回（默认 logger 为 textLogger 保留此防御分支）。
	tracePacketRx(nil, "client", wirePacket{}, 0)
	tracePacketTx(nil, "server", wireMeta{}, 0)
}

// -----------------------------------------------------------------------------
// types.go —— RemoteError / counters / dedupSet
// -----------------------------------------------------------------------------

func TestTypesRemoteError(t *testing.T) {
	re := &RemoteError{Status: StatusAuthFail, HandlerCode: 7}
	const want = "beacon-tower: remote status=auth_failed handlerCode=7"
	if got := re.Error(); got != want {
		t.Fatalf("RemoteError.Error() = %q，期望 %q", got, want)
	}
	if !errors.Is(re, ErrRemoteError) {
		t.Fatal("errors.Is(RemoteError, ErrRemoteError) 应为 true")
	}
	if got := re.Unwrap(); got != ErrRemoteError {
		t.Fatalf("RemoteError.Unwrap() = %v，期望 ErrRemoteError", got)
	}
	var target *RemoteError
	if !errors.As(error(re), &target) || target != re {
		t.Fatalf("errors.As 未取回原 *RemoteError: %+v", target)
	}

	// 零值：StatusOK + HandlerCode 0。
	const wantZero = "beacon-tower: remote status=ok handlerCode=0"
	if got := (&RemoteError{}).Error(); got != wantZero {
		t.Fatalf("零值 RemoteError.Error() = %q，期望 %q", got, wantZero)
	}
}

func TestCountersZeroAddMethods(t *testing.T) {
	var c counters
	if st := c.snapshot(); st != (Stats{}) {
		t.Fatalf("零值 counters snapshot = %+v，期望零值 Stats", st)
	}

	// 这四个 add* 在现有用例中为 0% 覆盖，这里逐个直调后断言 snapshot 对应字段。
	c.addReplay()
	c.addReplay()
	c.addUnknownCommand()
	c.addUnknownCommand()
	c.addUnknownCommand()
	c.addGetTimeout()
	c.addGetTimeout()
	c.addGetTimeout()
	c.addGetTimeout()
	c.addNoticeFailed(3)
	c.addNoticeFailed(2)

	st := c.snapshot()
	if st.Replays != 2 {
		t.Fatalf("Replays = %d，期望 2", st.Replays)
	}
	if st.UnknownCommands != 3 {
		t.Fatalf("UnknownCommands = %d，期望 3", st.UnknownCommands)
	}
	if st.GetTimeouts != 4 {
		t.Fatalf("GetTimeouts = %d，期望 4", st.GetTimeouts)
	}
	if st.NoticeFailed != 5 {
		t.Fatalf("NoticeFailed = %d，期望 5（3+2）", st.NoticeFailed)
	}
	// 未被触发的计数字段必须保持 0。
	zeros := []struct {
		name string
		got  uint64
	}{
		{"PacketsReceived", st.PacketsReceived},
		{"PacketsSent", st.PacketsSent},
		{"PacketsDropped", st.PacketsDropped},
		{"BytesReceived", st.BytesReceived},
		{"BytesSent", st.BytesSent},
		{"PacketErrors", st.PacketErrors},
		{"AuthFailures", st.AuthFailures},
		{"RateLimited", st.RateLimited},
		{"Retransmissions", st.Retransmissions},
		{"GetRequests", st.GetRequests},
		{"GetSuccesses", st.GetSuccesses},
		{"NoticeSent", st.NoticeSent},
		{"NoticeAcked", st.NoticeAcked},
	}
	for _, f := range zeros {
		if f.got != 0 {
			t.Fatalf("%s = %d，期望 0", f.name, f.got)
		}
	}
}

func TestCountersSnapshotAllFields(t *testing.T) {
	var c counters
	c.addReceived()
	c.addReceived()
	c.addSent()
	c.addDropped()
	c.addBytesReceived(1500)
	c.addBytesSent(900)
	c.addError()
	c.addAuthFail()
	c.addReplay()
	c.addRateLimited()
	c.addUnknownCommand()
	c.addRetransmission()
	c.addGetRequest()
	c.addGetSuccess()
	c.addGetTimeout()
	c.addNoticeSent()
	c.addNoticeAcked()
	c.addNoticeFailed(4)

	// Stats 全字段可直接比较（含 RTTStats），一次相等即覆盖 snapshot 全部赋值。
	want := Stats{
		PacketsReceived: 2,
		PacketsSent:     1,
		PacketsDropped:  1,
		BytesReceived:   1500,
		BytesSent:       900,
		PacketErrors:    1,
		AuthFailures:    1,
		Replays:         1,
		RateLimited:     1,
		UnknownCommands: 1,
		Retransmissions: 1,
		GetRequests:     1,
		GetSuccesses:    1,
		GetTimeouts:     1,
		NoticeSent:      1,
		NoticeAcked:     1,
		NoticeFailed:    4,
	}
	if got := c.snapshot(); got != want {
		t.Fatalf("snapshot 全字段不一致:\n got = %+v\nwant = %+v", got, want)
	}
}

func TestTypesDedupSetCapacityNormalization(t *testing.T) {
	// 非正容量归一化为 dedupWindowSize。
	d0 := newDedupSet(0)
	if d0.max != dedupWindowSize {
		t.Fatalf("newDedupSet(0).max = %d，期望 %d", d0.max, dedupWindowSize)
	}
	if d0.seen == nil {
		t.Fatal("newDedupSet(0).seen 不应为 nil")
	}
	dNeg := newDedupSet(-7)
	if dNeg.max != dedupWindowSize {
		t.Fatalf("newDedupSet(-7).max = %d，期望 %d", dNeg.max, dedupWindowSize)
	}
	dPos := newDedupSet(2)
	if dPos.max != 2 {
		t.Fatalf("newDedupSet(2).max = %d，期望 2", dPos.max)
	}
}

func TestTypesDedupSetMarkEviction(t *testing.T) {
	d := newDedupSet(3)
	if d.has(1) {
		t.Fatal("空集合不应命中 ID 1")
	}
	if dup := d.mark(1); dup {
		t.Fatal("首次 mark(1) 应返回 false")
	}
	if dup := d.mark(1); !dup {
		t.Fatal("重复 mark(1) 应返回 true")
	}
	for _, id := range []int64{2, 3} {
		if dup := d.mark(id); dup {
			t.Fatalf("首次 mark(%d) 应返回 false", id)
		}
		if !d.has(id) {
			t.Fatalf("mark(%d) 后 has 应为 true", id)
		}
	}

	// 第 4 个 ID 超过容量 3 → 淘汰最老的 1。
	if dup := d.mark(4); dup {
		t.Fatal("首次 mark(4) 应返回 false")
	}
	if d.has(1) {
		t.Fatal("溢出后最老 ID 1 应被淘汰")
	}
	for _, id := range []int64{2, 3, 4} {
		if !d.has(id) {
			t.Fatalf("溢出后 ID %d 应仍在集合中", id)
		}
	}

	// 被淘汰的 ID 重新 mark 视为新值；再次溢出淘汰下一个最老的 2。
	if dup := d.mark(1); dup {
		t.Fatal("被淘汰的 ID 1 重新 mark 应返回 false（按窗口滚动）")
	}
	if dup := d.mark(5); dup {
		t.Fatal("首次 mark(5) 应返回 false")
	}
	if d.has(2) {
		t.Fatal("再次溢出后 ID 2 应被淘汰")
	}
}

// -----------------------------------------------------------------------------
// 各 Stringer 的完整分支（含 default/unknown）
// -----------------------------------------------------------------------------

func TestStringerLogLevel(t *testing.T) {
	cases := []struct {
		level LogLevel
		want  string
	}{
		{LogLevelDebug, "debug"},
		{LogLevelInfo, "info"},
		{LogLevelWarn, "warn"},
		{LogLevelError, "error"},
		{LogLevel(-1), "log"}, // default 分支
		{LogLevel(4), "log"},
		{LogLevel(99), "log"},
	}
	for _, tc := range cases {
		if got := tc.level.String(); got != tc.want {
			t.Fatalf("LogLevel(%d).String() = %q，期望 %q", tc.level, got, tc.want)
		}
	}
}

func TestStringerStatusCode(t *testing.T) {
	cases := []struct {
		code StatusCode
		want string
	}{
		{StatusOK, "ok"},
		{StatusAuthFail, "auth_failed"},
		{StatusBadRequest, "bad_request"},
		{StatusHandlerError, "handler_error"},
		{StatusCode(4), "unknown"}, // default 分支
		{StatusCode(200), "unknown"},
		{StatusCode(255), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.code.String(); got != tc.want {
			t.Fatalf("StatusCode(%d).String() = %q，期望 %q", tc.code, got, tc.want)
		}
	}
}

func TestStringerQueueFullPolicy(t *testing.T) {
	cases := []struct {
		policy QueueFullPolicy
		want   string
	}{
		{QueueFullDrop, "drop"},
		{QueueFullBlock, "block"},
		{QueueFullPolicy(2), "unknown"}, // default 分支
		{QueueFullPolicy(-1), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.policy.String(); got != tc.want {
			t.Fatalf("QueueFullPolicy(%d).String() = %q，期望 %q", tc.policy, got, tc.want)
		}
	}
}

// -----------------------------------------------------------------------------
// metrics.go
// -----------------------------------------------------------------------------

func TestMetricsPrefixNormalization(t *testing.T) {
	cases := []struct {
		prefix string
		want   string
	}{
		{"", "beacon_tower"},             // 空 → 默认前缀
		{"beacon_tower", "beacon_tower"}, // 合法直接使用
		{"beacon", "beacon"},
		{"beacon-test", "beacon_test"}, // '-' → '_'
		{"beacon-tower-prod", "beacon_tower_prod"},
		{"9abc", "beacon_tower_9abc"}, // 数字开头 → 补前缀
		{"0", "beacon_tower_0"},
		{"_hidden_", "hidden"},  // 首尾下划线被 Trim
		{"---", "beacon_tower"}, // 全非法 → 规整后为空 → 默认前缀
		{"***", "beacon_tower"},
		{"  ", "beacon_tower"},
		{"a b", "a_b"}, // 空格 → '_'
		{"A1_b", "A1_b"},
		{"指标", "beacon_tower"}, // 非 ASCII → 全非法
	}
	for _, tc := range cases {
		if got := sanitizeMetricPrefix(tc.prefix); got != tc.want {
			t.Fatalf("sanitizeMetricPrefix(%q) = %q，期望 %q", tc.prefix, got, tc.want)
		}
	}
}

func TestMetricsNoRTTSamples(t *testing.T) {
	text := Stats{PacketsReceived: 3}.PrometheusText("")
	if !strings.Contains(text, "beacon_tower_packets_received_total 3") {
		t.Fatalf("空 prefix 应使用默认前缀并输出计数:\n%s", text)
	}
	if !strings.Contains(text, "beacon_tower_rtt_samples_total 0") {
		t.Fatalf("应输出 rtt_samples_total 0:\n%s", text)
	}
	// 无样本时不输出任何 RTT 分位 gauge：没有任何 rtt_p* 样例行，只有 rtt_samples_total 的样例行。
	if got := strings.Count(text, "\nbeacon_tower_rtt_p"); got != 0 {
		t.Fatalf("无 RTT 样本时出现 %d 条 rtt_p* 样例行，期望 0:\n%s", got, text)
	}
	if got := strings.Count(text, "\nbeacon_tower_rtt_samples_total 0"); got != 1 {
		t.Fatalf("rtt_samples_total 样例行数 = %d，期望 1:\n%s", got, text)
	}
	for _, gauge := range []string{"rtt_p50_nanoseconds", "rtt_p95_nanoseconds", "rtt_p99_nanoseconds", "rtt_avg_nanoseconds", "rtt_max_nanoseconds"} {
		if strings.Contains(text, gauge) {
			t.Fatalf("无 RTT 样本时不应输出 %q:\n%s", gauge, text)
		}
	}
}

func TestMetricsRTTGauges(t *testing.T) {
	st := Stats{
		RTT: RTTStats{
			Count: 5,
			P50:   2 * time.Millisecond,
			P95:   3 * time.Millisecond,
			P99:   4 * time.Millisecond,
			Avg:   2500 * time.Microsecond,
			Max:   5 * time.Millisecond,
		},
	}
	text := st.PrometheusText("beacon")
	if !strings.Contains(text, "beacon_rtt_samples_total 5") {
		t.Fatalf("应有 5 个 RTT 样本:\n%s", text)
	}

	// 5 个分位 gauge 以纳秒为单位输出，且按 key 升序（avg,max,p50,p95,p99）。
	want := []struct {
		name  string
		nanos int64
	}{
		{"beacon_rtt_avg_nanoseconds", int64(2500 * time.Microsecond)},
		{"beacon_rtt_max_nanoseconds", int64(5 * time.Millisecond)},
		{"beacon_rtt_p50_nanoseconds", int64(2 * time.Millisecond)},
		{"beacon_rtt_p95_nanoseconds", int64(3 * time.Millisecond)},
		{"beacon_rtt_p99_nanoseconds", int64(4 * time.Millisecond)},
	}
	lastIdx := -1
	for _, w := range want {
		if !strings.Contains(text, fmt.Sprintf("%s %d", w.name, w.nanos)) {
			t.Fatalf("缺少 %s = %d:\n%s", w.name, w.nanos, text)
		}
		if !strings.Contains(text, "# TYPE "+w.name+" gauge") {
			t.Fatalf("%s 应声明为 gauge:\n%s", w.name, text)
		}
		idx := strings.Index(text, w.name)
		if idx <= lastIdx {
			t.Fatalf("RTT 分位未按 key 升序输出：%s 位置 %d <= 前一项 %d", w.name, idx, lastIdx)
		}
		lastIdx = idx
	}
	if got := strings.Count(text, "\nbeacon_rtt_p"); got != 3 {
		t.Fatalf("p50/p95/p99 样例行数 = %d，期望 3:\n%s", got, text)
	}
}
