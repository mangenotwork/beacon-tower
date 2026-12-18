package udp

// OBS-04：把 Stats 导出为 Prometheus 文本格式（零第三方依赖），可直接挂到 HTTP /metrics。

import (
	"fmt"
	"sort"
	"strings"
)

func sanitizeMetricPrefix(prefix string) string {
	if prefix == "" {
		return "beacon_tower"
	}
	var b strings.Builder
	for _, r := range prefix {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			// Prometheus 指标名只允许 [a-zA-Z0-9_]，其余一律替换为下划线。
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "beacon_tower"
	}
	if out[0] >= '0' && out[0] <= '9' {
		return "beacon_tower_" + out
	}
	return out
}

func promLine(b *strings.Builder, name, help, typ string, value interface{}) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s %s\n", name, typ)
	fmt.Fprintf(b, "%s %v\n", name, value)
}

// PrometheusText 生成 Prometheus 文本格式指标（OBS-04）。
//
// 用法：
//
//	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
//	    _, _ = io.WriteString(w, s.Stats().PrometheusText("beacon_tower"))
//	})
//
// prefix 为空时使用 "beacon_tower"；RTT 分位以纳秒为单位的 gauge 暴露。
func (st Stats) PrometheusText(prefix string) string {
	p := sanitizeMetricPrefix(prefix)
	var b strings.Builder
	metric := func(suffix string) string { return p + "_" + suffix }

	promLine(&b, metric("packets_received_total"), "UDP 数据报接收数", "counter", st.PacketsReceived)
	promLine(&b, metric("packets_sent_total"), "UDP 数据报发送数", "counter", st.PacketsSent)
	promLine(&b, metric("packets_dropped_total"), "因队列满/限速等原因丢弃的数据报数", "counter", st.PacketsDropped)
	promLine(&b, metric("bytes_received_total"), "接收字节数", "counter", st.BytesReceived)
	promLine(&b, metric("bytes_sent_total"), "发送字节数", "counter", st.BytesSent)
	promLine(&b, metric("packet_errors_total"), "解包/分发错误数", "counter", st.PacketErrors)
	promLine(&b, metric("auth_failures_total"), "认证/准入失败数", "counter", st.AuthFailures)
	promLine(&b, metric("replays_total"), "重放窗口拒绝数", "counter", st.Replays)
	promLine(&b, metric("rate_limited_total"), "被每 IP 限速丢弃数", "counter", st.RateLimited)
	promLine(&b, metric("unknown_commands_total"), "未知指令丢弃数", "counter", st.UnknownCommands)
	promLine(&b, metric("retransmissions_total"), "在线重传次数", "counter", st.Retransmissions)
	promLine(&b, metric("get_requests_total"), "Get 请求总数", "counter", st.GetRequests)
	promLine(&b, metric("get_successes_total"), "Get 成功数", "counter", st.GetSuccesses)
	promLine(&b, metric("get_timeouts_total"), "Get 超时数", "counter", st.GetTimeouts)
	promLine(&b, metric("notice_sent_total"), "Notice 写出目标次数（含重试）", "counter", st.NoticeSent)
	promLine(&b, metric("notice_acked_total"), "Notice 收到 ACK 的目标次数", "counter", st.NoticeAcked)
	promLine(&b, metric("notice_failed_total"), "Notice 最终失败的目标数", "counter", st.NoticeFailed)
	promLine(&b, metric("backlog_length"), "客户端内存积压条数", "gauge", st.BacklogLength)
	promLine(&b, metric("online_clients"), "服务端在线客户端数", "gauge", st.OnlineClients)
	promLine(&b, metric("rtt_samples_total"), "RTT 样本数", "counter", st.RTT.Count)
	if st.RTT.Count > 0 {
		rtt := map[string]int64{
			"p50": int64(st.RTT.P50),
			"p95": int64(st.RTT.P95),
			"p99": int64(st.RTT.P99),
			"avg": int64(st.RTT.Avg),
			"max": int64(st.RTT.Max),
		}
		keys := make([]string, 0, len(rtt))
		for k := range rtt {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			promLine(&b, metric("rtt_"+k+"_nanoseconds"), "RTT 近似统计（纳秒）", "gauge", rtt[k])
		}
	}
	return b.String()
}
