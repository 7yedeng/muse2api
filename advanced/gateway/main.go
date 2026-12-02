package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/CoolkHz/muse-protocol-go/login"
	"github.com/CoolkHz/muse-protocol-go/muse"
)

const listenAddress = "127.0.0.1:18688"
const modelName = "muse-default"

func main() {
	key := os.Getenv("MUSE_API_KEY")
	if len(key) < 24 {
		log.Fatal("MUSE_API_KEY must contain at least 24 characters; value is never logged")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	proxy := os.Getenv("MUSE_PROXY")
	client := muse.NewProtoEngine(&muse.Config{
		Proxy: proxy, DataDir: "data", ApprovalPolicy: "deny", Timezone: "Asia/Shanghai",
	}, slog.New(newSafeSDKHandler(os.Stderr)))
	defer client.Close()
	var err error
	s := newGateway(ctx, key, client, login.Login, proxy)
	if err := s.configureListenAddress(os.Getenv("MUSE_LISTEN_ADDRESS")); err != nil {
		log.Fatal("MUSE_LISTEN_ADDRESS must use a numeric loopback IP and an explicit valid port")
	}
	if err := s.enableMedia("data"); err != nil {
		log.Fatal("media task storage could not be initialized")
	}
	s.store, err = newLocalSnapshotStore("data", os.Getenv("MUSE_SESSION_KEY"), os.Getenv("MUSE_LEGACY_SESSION_FILE"), os.Getenv("MUSE_EXPECTED_EMAIL"))
	if err != nil {
		log.Fatal("Private session storage is not configured correctly")
	}
	if os.Getenv("MUSE_TRUST_RELAY_OWNER") == "true" {
		s.trustedRelayOwner = true
		log.Print("Private relay-owner mode enabled; expose only through a trusted authenticated edge")
	} else {
		s.standaloneOwnerID, err = loadStandaloneOwner("data/private")
		if err != nil {
			log.Fatal("Standalone owner storage is unavailable")
		}
	}
	if expected := os.Getenv("MUSE_EXPECTED_EMAIL"); expected != "" {
		normalized, err := login.NormalizeEmail(expected)
		if err != nil {
			log.Fatal("invalid expected Muse account configuration")
		}
		s.expectedEmail = normalized
	}
	client.SetHooks(s.rotateCookies, nil)
	go client.Janitor(ctx)
	email, password := os.Getenv("MUSE_EMAIL"), os.Getenv("MUSE_PASSWORD")
	_ = os.Unsetenv("MUSE_PASSWORD")
	resuming := s.restoreStoredSession()
	if !resuming && email != "" && password != "" {
		if err := s.startLogin(email, password); err != nil {
			log.Fatal("invalid Muse login configuration; check email and password locally")
		}
	}
	password = ""
	server := &http.Server{
		Addr: s.listenHost, Handler: s, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 120 * time.Second, IdleTimeout: time.Minute,
		MaxHeaderBytes: 16 << 10,
	}
	go func() {
		<-ctx.Done()
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("Muse local gateway: http://%s/setup (loopback only)", s.listenHost)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("gateway stopped; verify the local port is available")
	}
}
