package main

// privlab controller: the real controller (controller.ServicesExtra, the
// same services `eridian run` starts for the controller role) with two
// lab substitutions only: the AWS adapter talks to the mock EC2 API on
// the public network, and package downloads trust the lab mirror's CA.
// The SSH installer, enrollment, reach dialer, control stream, ACME and
// everything else are the production code paths.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"eridian/internal/cloud"
	"eridian/internal/cloud/aws"
	"eridian/internal/cloud/aws/awsmock"
	"eridian/internal/config"
	"eridian/internal/lifecycle"
	"eridian/internal/roles/controller"
)

func runController(args []string) {
	fs := flag.NewFlagSet("controller", flag.ExitOnError)
	cfgPath := fs.String("config", "/etc/eridian/eridian.json", "controller configuration")
	awsURL := fs.String("aws", "http://198.51.100.10:4566", "mock EC2 API base URL")
	pkgCA := fs.String("pkg-ca", "/etc/eridian/pkg-ca.pem", "CA of the package mirror")
	level := fs.String("log", "info", "log level")
	_ = fs.Parse(args)
	cfg, err := config.Load(*cfgPath, nil)
	if err != nil {
		log.Fatal(err)
	}
	pool, _ := x509.SystemCertPool()
	if pool == nil {
		pool = x509.NewCertPool()
	}
	if b, err := os.ReadFile(*pkgCA); err == nil {
		pool.AppendCertsFromPEM(b)
	}
	pkgClient := &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment,
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	provider := aws.New(aws.Options{Endpoint: awsmock.Endpoint(*awsURL), HTTPClient: &http.Client{Timeout: 30 * time.Second}})
	var lv slog.Level
	_ = lv.UnmarshalText([]byte(*level))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lv}))
	svcs := controller.ServicesExtra(cfg, logger, controller.Extras{CloudProviders: []cloud.Provider{provider}, CloudHTTPClient: pkgClient})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := (&lifecycle.Group{Logger: logger, ShutdownTimeout: 15 * time.Second}).Run(ctx, svcs...); err != nil {
		log.Fatal(err)
	}
}

func cancelCtx() context.Context { return context.Background() }

func fmtReady() { os.Stdout.WriteString("READY\n") }
