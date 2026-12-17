// 安全示例：服务端（IP 白名单 + 每 IP 限速 + 显式凭据）。
//
// 运行：cd _examples && go run ./security/server
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	s, err := udp.NewServers("127.0.0.1", 12347,
		udp.WithName("center"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		// SEC-08：只允许本机来源（支持精确 IP 与 CIDR）。
		udp.WithIPAllowList([]string{"127.0.0.1/32"}),
		udp.WithIPDenyList([]string{"10.0.0.0/8"}),
		// SEC-07：每 IP 每秒 200 个包、突发 50；空闲桶 5 分钟回收。
		udp.WithRateLimit(200, 50),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	if err := s.PutHandleFunc("report", func(_ *udp.Servers, _ *udp.ClientInfo, body []byte) error {
		log.Printf("收到上报: %s", body)
		return nil
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}

	if err := s.Start(); err != nil {
		log.Fatal("Start: ", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	log.Printf("退出时统计: %+v", s.Stats())
	_ = s.StopContext(stopCtx)
}
