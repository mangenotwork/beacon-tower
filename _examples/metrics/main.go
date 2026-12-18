// 可观测性示例：把 Stats 暴露为 Prometheus 文本格式（OBS-04，零第三方依赖）。
//
// 运行：cd _examples && go run ./metrics
// 然后：curl -s http://127.0.0.1:9090/metrics
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	s, err := udp.NewServers("127.0.0.1", 12349,
		udp.WithName("center"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	infoCh := make(chan *udp.ClientInfo, 16)
	if err := s.PutHandleFunc("report", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
		select {
		case infoCh <- c:
		default:
		}
		log.Printf("收到上报: %s", body)
		return nil
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}
	if err := s.GetHandleFunc("status", func(_ *udp.Servers, _ []byte) (int, []byte) {
		return udp.HandlerOK, []byte("ok")
	}); err != nil {
		log.Fatal("GetHandleFunc: ", err)
	}

	// OBS-02：事件 Hook 直接转成日志/指标管道。
	s.OnEvent(func(ev udp.Event) {
		log.Printf("事件: %s", ev)
	})

	if err := s.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	c, err := udp.NewClient("127.0.0.1:12349",
		udp.WithName("node1"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		udp.WithServerName("center"),
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}
	if err := c.Start(); err != nil {
		log.Fatal("Client.Start: ", err)
	}
	c.OnEvent(func(ev udp.Event) { log.Printf("客户端事件: %s", ev) })

	// OBS-04：/metrics 暴露服务端 Stats。
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = fmt.Fprint(w, s.Stats().PrometheusText("beacon_tower"))
	})
	srv := &http.Server{Addr: "127.0.0.1:9090", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("metrics server: %v", err)
		}
	}()
	log.Println("指标地址: http://127.0.0.1:9090/metrics")

	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if err := c.Put("report", []byte("tick")); err != nil {
				log.Printf("Put: %v", err)
			}
			if _, err := c.Get("status", nil); err != nil {
				log.Printf("Get: %v", err)
			}
			if _, err := c.Ping(); err != nil {
				log.Printf("Ping: %v", err)
			}
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	_ = c.Stop()
	_ = s.Stop()
}
