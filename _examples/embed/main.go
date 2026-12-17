// 嵌入示例：同一进程同时跑服务端与客户端，演示 Start/Stop/Wait 与 Server.Set/GetFromClient。
//
// 运行：cd _examples && go run ./embed
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	s, err := udp.NewServers("127.0.0.1", 12348,
		udp.WithName("center"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	infoCh := make(chan *udp.ClientInfo, 1)
	// Put 里拿到 ClientInfo 后，可直接 Set / GetFromClient（DX-07）。
	if err := s.PutHandleFunc("report", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
		log.Printf("上报: %s", body)
		select {
		case infoCh <- c:
		default:
		}
		return nil
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}

	c, err := udp.NewClient("127.0.0.1:12348",
		udp.WithName("node1"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		udp.WithServerName("center"),
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}
	if err := c.GetHandleFunc("status", func(_ *udp.Client, _ []byte) (int, []byte) {
		return udp.HandlerOK, []byte("status-ok")
	}); err != nil {
		log.Fatal("GetHandleFunc: ", err)
	}
	if err := c.NoticeHandleFunc("notice", func(_ *udp.Client, data []byte) {
		log.Printf("收到 Set 下发: %s", data)
	}); err != nil {
		log.Fatal("NoticeHandleFunc: ", err)
	}

	if err := s.Start(); err != nil {
		log.Fatal("Servers.Start: ", err)
	}
	if err := c.Start(); err != nil {
		log.Fatal("Client.Start: ", err)
	}

	// 等待握手完成（Start 立即发起 Connect；本示例不依赖内部状态查询以外的接口）。
	deadline := time.Now().Add(3 * time.Second)
	for !c.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !c.Connected() {
		log.Fatal("客户端未完成握手")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.PutContext(ctx, "report", []byte("embedded")); err != nil {
		log.Fatal("PutContext: ", err)
	}

	var info *udp.ClientInfo
	select {
	case info = <-infoCh:
	case <-time.After(2 * time.Second):
		log.Fatal("未拿到 ClientInfo")
	}
	if res, err := s.Set(info, "notice", []byte("hello-from-set"), nil); err != nil {
		log.Printf("Set: %v (res=%+v)", err, res)
	}
	if rsp, err := s.GetFromClient(info, "status", nil); err != nil {
		log.Printf("GetFromClient: %v", err)
	} else {
		log.Printf("GetFromClient 返回: %s", rsp)
	}

	fmt.Println("嵌入示例完成，开始优雅停止")
	_ = c.Stop()
	_ = s.Stop()
}
