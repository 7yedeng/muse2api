package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	path := flag.String("config", "router.json", "private router configuration file")
	flag.Parse()
	c, err := readConfig(*path)
	if err != nil {
		log.Fatal("Router configuration rejected; inspect the private local configuration.")
	}
	rt, err := newRouter(c)
	if err != nil {
		log.Fatal("Router state or configuration unavailable; no requests were dispatched.")
	}
	defer rt.close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{Addr: c.Listen, Handler: rt, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 120 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	log.Print("Muse slot router ready on configured loopback listener.")
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Print("Router stopped; inspect local service configuration.")
	}
	stop()
	<-stopped
}
