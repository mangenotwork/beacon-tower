// 基础示例：客户端。
//
// 运行：cd _examples && go run ./basic/client
package main

import (
	"context"
	"fmt"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	c, err := udp.NewClient("127.0.0.1:12345",
		udp.WithName("node1"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		udp.WithServerName("center"), // SEC-06：校验服务端身份
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}

	if err := c.GetHandleFunc("status", func(_ *udp.Client, param []byte) (int, []byte) {
		return udp.HandlerOK, []byte("client status ok")
	}); err != nil {
		log.Fatal("GetHandleFunc: ", err)
	}

	// DX-03：观察每条 Put 的最终结果（成功 / 服务端拒绝 / handler 返回 error）。
	if err := c.PutResultHandleFunc(func(_ *udp.Client, r udp.PutResult) {
		if r.Err != nil {
			log.Printf("Put 被拒绝: label=%s status=%s err=%v", r.Label, r.Status, r.Err)
		}
	}); err != nil {
		log.Fatal("PutResultHandleFunc: ", err)
	}

	if err := c.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for n := 1; ; n++ {
			select {
			case <-ticker.C:
				if err := c.Put("report", []byte(fmt.Sprintf("第 %d 条数据", n))); err != nil {
					log.Printf("Put: %v", err)
				}
				if rsp, err := c.Get("hello", nil); err != nil {
					log.Printf("Get: %v", err)
				} else {
					log.Printf("Get 返回: %s", rsp)
				}
				if rtt, err := c.Ping(); err != nil {
					log.Printf("Ping: %v", err)
				} else {
					log.Printf("RTT: %s", rtt)
				}
			}
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.StopContext(stopCtx); err != nil {
		log.Printf("Stop: %v", err)
	}
}
