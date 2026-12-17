// 安全示例：客户端（显式凭据 + 服务端身份校验 + Put 结果观测）。
//
// 运行：cd _examples && go run ./security/client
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
	c, err := udp.NewClient("127.0.0.1:12347",
		udp.WithName("node1"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		udp.WithServerName("center"), // SEC-06：校验服务端回显 nonce + 服务端名称
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}

	if err := c.PutResultHandleFunc(func(_ *udp.Client, r udp.PutResult) {
		if r.Err != nil {
			log.Printf("Put 结果: label=%s status=%s err=%v", r.Label, r.Status, r.Err)
		}
	}); err != nil {
		log.Fatal("PutResultHandleFunc: ", err)
	}

	if err := c.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if err := c.Put("report", []byte("ping")); err != nil {
				log.Printf("Put: %v", err)
			}
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.StopContext(stopCtx)
}
