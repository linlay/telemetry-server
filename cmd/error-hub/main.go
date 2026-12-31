package main

import (
	"context"
	"crypto/rsa"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/linlay/error-hub-server/internal/gateway"
	"github.com/linlay/error-hub-server/ui"
)

func publicKey(path string) *rsa.PublicKey {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	key, err := jwt.ParseRSAPublicKeyFromPEM(pem)
	if err != nil || key.N.BitLen() < 2048 {
		return nil
	}
	return key
}

func main() {
	syscall.Umask(0077)
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:8188"
	}
	dir := os.Getenv("DATA_DIR")
	if dir == "" {
		dir = "data"
	}
	cfg := gateway.Config{Dir: dir, InitialPassword: os.Getenv("INITIAL_ADMIN_PASSWORD"), Secure: os.Getenv("COOKIE_SECURE") == "true", UI: ui.Assets()}
	if path, specified := os.LookupEnv("PROJECTS_FILE"); specified {
		cfg.ProjectsFile = path
	} else if _, err := os.Stat("projects.yml"); !errors.Is(err, os.ErrNotExist) {
		cfg.ProjectsFile = "projects.yml"
	}
	cfg.SigningArchive = os.Getenv("TELEMETRY_SIGNING_ARCHIVE_JWKS")
	cfg.SigningKey = os.Getenv("TELEMETRY_SIGNING_KEY")
	cfg.SSOIssuer = os.Getenv("TELEMETRY_SSO_ISSUER")
	cfg.SSOAudience = os.Getenv("TELEMETRY_SSO_AUDIENCE")
	if pemPath := os.Getenv("TELEMETRY_SSO_PUBLIC_KEY"); pemPath != "" || cfg.SSOIssuer != "" || cfg.SSOAudience != "" {
		if cfg.SSOIssuer == "" || cfg.SSOAudience == "" || pemPath == "" {
			log.Fatal("SSO requires issuer, audience and RSA public key file")
		}
		cfg.SSOPublicKey = publicKey(pemPath)
		if cfg.SSOPublicKey == nil {
			log.Fatal("cannot load SSO RSA public key")
		}
	}
	cfg.BindingIssuer = os.Getenv("TELEMETRY_BINDING_ID_ISSUER")
	cfg.BindingAudience = os.Getenv("TELEMETRY_BINDING_ID_AUDIENCE")
	cfg.EmployeeClaim = os.Getenv("TELEMETRY_BINDING_EMPLOYEE_CLAIM")
	if path := os.Getenv("TELEMETRY_BINDING_ID_PUBLIC_KEY"); path != "" || cfg.BindingIssuer != "" || cfg.BindingAudience != "" || cfg.EmployeeClaim != "" {
		if path != "" && cfg.BindingIssuer != "" && cfg.BindingAudience != "" && cfg.EmployeeClaim != "" {
			cfg.BindingPublicKey = publicKey(path)
		}
		if cfg.BindingPublicKey == nil {
			log.Print("DesktopIdentity disabled: incomplete configuration or invalid RSA public key")
		}
	}
	for v := range strings.SplitSeq(os.Getenv("TELEMETRY_ALLOWED_HOSTS"), ",") {
		if host := strings.TrimSpace(v); host != "" {
			cfg.AllowedHosts = append(cfg.AllowedHosts, host)
		}
	}
	for v := range strings.SplitSeq(os.Getenv("TRUSTED_PROXIES"), ",") {
		if s := strings.TrimSpace(v); s != "" {
			cfg.Proxies = append(cfg.Proxies, s)
		}
	}
	app, err := gateway.Open(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer app.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := http.Server{Addr: addr, Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				shutdown, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				if err := server.Shutdown(shutdown); err != nil {
					log.Println(err)
				}
				return
			case now := <-tick.C:
				if err := app.Clean(ctx, now); err != nil {
					log.Println("retention:", err)
				}
			}
		}
	}()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("Telemetry listening at %s", ln.Addr())
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-done
}
