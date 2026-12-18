package main

// benchgate 解析逻辑的最小单测（库本身不依赖该工具，CI 用它做回归门禁）。

import (
	"os"
	"path/filepath"
	"testing"
)

func writeBench(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func TestParseBenchFile(t *testing.T) {
	dir := t.TempDir()
	p := writeBench(t, dir, "bench.txt", `goos: linux
goarch: amd64
pkg: example
BenchmarkSealOpenPacket-12       1000000  1119 ns/op  3256 B/op  11 allocs/op
BenchmarkEncodePayload/64B-12     180000  6196 ns/op   830 B/op   6 allocs/op
BenchmarkEndToEndPut-12            38000 31714 ns/op       0 lost 31549 put/s
PASS
ok  	example	1.0s
`)
	entries, err := parseBenchFile(p)
	if err != nil {
		t.Fatalf("parseBenchFile: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("解析条数 = %d，期望 3", len(entries))
	}
	if got := entries["BenchmarkSealOpenPacket"].ns; got != 1119 {
		t.Fatalf("BenchmarkSealOpenPacket ns = %v，期望 1119", got)
	}
	if got := entries["BenchmarkEncodePayload/64B"].ns; got != 6196 {
		t.Fatalf("子基准名应去掉 -GOMAXPROCS 后缀，实际 %v", got)
	}
	if got := entries["BenchmarkEndToEndPut"].ns; got != 31714 {
		t.Fatalf("BenchmarkEndToEndPut ns = %v，期望 31714", got)
	}
}

func TestParseBenchFileMissing(t *testing.T) {
	if _, err := parseBenchFile(filepath.Join(t.TempDir(), "absent.txt")); err == nil {
		t.Fatal("不存在的文件应返回错误")
	}
}

func TestParseBenchFileIgnoresGarbage(t *testing.T) {
	dir := t.TempDir()
	p := writeBench(t, dir, "garbage.txt", "not a benchmark\nBenchmarkX without-ns-op\n")
	entries, err := parseBenchFile(p)
	if err != nil {
		t.Fatalf("parseBenchFile: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("垃圾行不应解析出 benchmark，实际 %d", len(entries))
	}
}
