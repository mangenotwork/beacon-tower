// 通知示例：服务端（S → C 广播，逐节点 ACK）。
//
// 运行：cd _examples && go run ./notice/server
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
	s, err := udp.NewServers("127.0.0.1", 12346,
		udp.WithName("center"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			res, err := s.NoticeAll("notice", []byte("hello-notice"),
				&udp.NoticeRetry{MaxRetry: 2, RetryInterval: 200 * time.Millisecond})
			if err != nil {
				log.Printf("NoticeAll: %v (acked=%v failed=%v)", err, res.Acked, res.Failed)
				continue
			}
			log.Printf("NoticeAll 完成: total=%d acked=%v", res.Total, res.Acked)
		}
	}()

	if err := s.Start(); err != nil {
		log.Fatal("Start: ", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.StopContext(stopCtx)
}
