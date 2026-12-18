// Command benchgate 比较两次 `go test -bench` 输出，发现显著性能回退时以非零退出码失败。
//
// 用法：
//
//	go run ./benchgate <旧 bench 输出> <新 bench 输出> [阈值百分比=25] [最小绝对差ns=1000]
//
// 行为：
//   - 只比较两边都存在的 benchmark（按去掉末尾 "-GOMAXPROCS" 后的名字匹配）；
//   - 新结果比旧结果慢超过 threshold%，且绝对差超过 minDeltaNs 才判定回退；
//   - 旧文件不存在或为空时打印提示并成功退出（首次运行/缓存未命中不阻塞 CI）。
//
// 仅标准库实现，属于仓库根 module 的维护工具，不被 udp 库依赖。
package main

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var trailingCPU = regexp.MustCompile(`-[0-9]+$`)

type benchEntry struct {
	name string
	ns   float64
}

func parseBenchFile(path string) (map[string]benchEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	out := make(map[string]benchEntry)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") {
			continue
		}
		for i := 1; i < len(fields)-1; i++ {
			if fields[i+1] != "ns/op" {
				continue
			}
			ns, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				continue
			}
			name := trailingCPU.ReplaceAllString(fields[0], "")
			out[name] = benchEntry{name: name, ns: ns}
			break
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "用法: benchgate <old.txt> <new.txt> [thresholdPercent] [minDeltaNs]")
		os.Exit(2)
	}
	oldPath, newPath := os.Args[1], os.Args[2]
	threshold := 25.0
	minDelta := 1000.0
	if len(os.Args) >= 4 {
		if v, err := strconv.ParseFloat(os.Args[3], 64); err == nil && v >= 0 {
			threshold = v
		}
	}
	if len(os.Args) >= 5 {
		if v, err := strconv.ParseFloat(os.Args[4], 64); err == nil && v >= 0 {
			minDelta = v
		}
	}

	oldEntries, err := parseBenchFile(oldPath)
	if err != nil {
		fmt.Printf("benchgate: 旧基准不可用（%v），跳过回归门禁\n", err)
		return
	}
	newEntries, err := parseBenchFile(newPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchgate: 读取新基准失败: %v\n", err)
		os.Exit(1)
	}
	if len(oldEntries) == 0 || len(newEntries) == 0 {
		fmt.Println("benchgate: 基准为空，跳过回归门禁")
		return
	}

	names := make([]string, 0, len(newEntries))
	for name := range newEntries {
		if _, ok := oldEntries[name]; ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		fmt.Println("benchgate: 新旧基准没有可比较项，跳过")
		return
	}

	regressed := 0
	fmt.Printf("benchgate: 比较 %d 项（阈值 %.1f%%，最小绝对差 %.0f ns）\n", len(names), threshold, minDelta)
	for _, name := range names {
		o, n := oldEntries[name], newEntries[name]
		if o.ns <= 0 || n.ns <= 0 {
			continue
		}
		ratio := (n.ns - o.ns) / o.ns * 100
		flag := ""
		if ratio > threshold && (n.ns-o.ns) > minDelta {
			flag = "  <-- REGRESSION"
			regressed++
		}
		fmt.Printf("  %-42s %10.1f -> %10.1f ns/op  %+6.1f%%%s\n", name, o.ns, n.ns, ratio, flag)
	}
	if regressed > 0 {
		fmt.Fprintf(os.Stderr, "benchgate: 检测到 %d 项性能回退\n", regressed)
		os.Exit(1)
	}
	fmt.Println("benchgate: 未发现显著回退")
}
