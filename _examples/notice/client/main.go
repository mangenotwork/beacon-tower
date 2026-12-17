// 通知示例：客户端。
//
// 运行：cd _examples && go run ./notice/client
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
	c, err := udp.NewClient("127.0.0.1:12346",
		udp.WithName("node1"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		udp.WithServerName("center"),
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}

	if err := c.NoticeHandleFunc("notice", func(_ *udp.Client, data []byte) {
		log.Printf("收到通知: %s", data)
	}); err != nil {
		log.Fatal("NoticeHandleFunc: ", err)
	}

	if err := c.Start(); err != nil {
		log.Fatal("Start: ", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.StopContext(stopCtx)
}
