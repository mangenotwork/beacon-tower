// 基础示例：服务端。
//
// 运行：cd _examples && go run ./basic/server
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
	s, err := udp.NewServers("127.0.0.1", 12345,
		udp.WithName("center"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	// Put 处理器返回 error 时，客户端会收到 StatusHandlerError（可通过 PutResultHandleFunc 观测）。
	if err := s.PutHandleFunc("report", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
		log.Printf("收到 %s(%s) 上报: %s", c.Name, c.Addr, body)
		return nil
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}

	if err := s.GetHandleFunc("hello", func(s *udp.Servers, param []byte) (int, []byte) {
		return udp.HandlerOK, []byte("hello from " + s.GetServersName())
	}); err != nil {
		log.Fatal("GetHandleFunc: ", err)
	}

	if err := s.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	// 生命周期归宿主程序：库不接管信号、不 os.Exit。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.StopContext(stopCtx); err != nil {
		log.Printf("Stop: %v", err)
	}
}
