package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"droid-mic/internal/audio"
	"droid-mic/internal/auth"
	"droid-mic/internal/dictate"
	"droid-mic/internal/server"
	"droid-mic/internal/tlsutil"

	"github.com/mdp/qrterminal/v3"
)

func main() {
	var (
		port        = flag.Int("port", 8443, "HTTPS/WSS listen port")
		bind        = flag.String("bind", "", "Bind IPv4 address (default: auto-detected LAN IP)")
		sinkName    = flag.String("sink-name", audio.DefaultSinkName, "PipeWire virtual source sink name")
		description = flag.String("description", audio.DefaultDescription, "PipeWire virtual mic description")
		allowPaste  = flag.Bool("allow-paste", false, "Allow Quick Dictate to simulate Ctrl+V paste (default: off)")
		idleTimeout = flag.Duration("idle-timeout", server.DefaultIdleTimeout, "Mute and disconnect after idle duration")
		noQR        = flag.Bool("no-qr", false, "Disable terminal QR code output")
	)
	flag.Parse()

	logger := log.New(os.Stdout, "[droid-mic] ", log.LstdFlags)

	bindAddr := *bind
	if bindAddr == "" {
		detected, err := tlsutil.DetectLANIP()
		if err != nil {
			logger.Fatalf("detect LAN IP: %v", err)
		}
		bindAddr = detected
	}
	bindIP := net.ParseIP(bindAddr)
	if bindIP == nil {
		logger.Fatalf("invalid --bind IP address: %q", bindAddr)
	}

	certDir, err := tlsutil.DefaultCertDir()
	if err != nil {
		logger.Fatalf("resolve cert dir: %v", err)
	}
	tlsCert, certPaths, err := tlsutil.EnsureCert(certDir, bindIP)
	if err != nil {
		logger.Fatalf("ensure TLS cert: %v", err)
	}
	logger.Printf("TLS cert ready: %s", certPaths.Cert)

	authMgr, err := auth.NewManager()
	if err != nil {
		logger.Fatalf("init auth: %v", err)
	}

	pwBridge := audio.NewPipeWireBridge(audio.Config{
		SinkName:    *sinkName,
		Description: *description,
		Logger:      logger,
	})
	if err := pwBridge.Start(context.Background()); err != nil {
		logger.Fatalf("start PipeWire virtual mic: %v", err)
	}
	defer func() {
		if err := pwBridge.Close(); err != nil {
			logger.Printf("PipeWire cleanup error: %v", err)
		} else {
			logger.Printf("PipeWire virtual mic %q unloaded cleanly", *sinkName)
		}
	}()

	clipBridge := dictate.NewClipboardBridge(*allowPaste, nil)

	srv := server.New(server.Config{
		Auth:        authMgr,
		Audio:       pwBridge,
		Dictate:     clipBridge,
		AllowPaste:  *allowPaste,
		IdleTimeout: *idleTimeout,
		Logger:      logger,
	})

	addr := fmt.Sprintf("%s:%d", bindAddr, *port)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{tlsCert},
		},
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Fatalf("listen %s: %v", addr, err)
	}
	tlsLn := tls.NewListener(ln, httpSrv.TLSConfig)

	pairingURL := fmt.Sprintf("https://%s:%d/?t=%s", bindAddr, *port, authMgr.Token())
	pasteState := "off"
	if *allowPaste {
		pasteState = "on"
	}

	fmt.Println()
	fmt.Printf("droid-mic ready\n")
	fmt.Printf("Mode:        PipeWire Virtual Mic (%s) + Quick Dictate (allow-paste: %s)\n", *description, pasteState)
	fmt.Printf("Pairing URL: %s\n", pairingURL)
	fmt.Printf("Note:        First time in Chrome Android, tap Advanced -> Proceed to trust the local self-signed cert.\n")
	if !*noQR {
		fmt.Println()
		qrterminal.GenerateHalfBlock(pairingURL, qrterminal.L, os.Stdout)
		fmt.Println()
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(tlsLn)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Printf("received %s, shutting down...", sig)
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			logger.Printf("server error: %v", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Printf("HTTP shutdown error: %v", err)
	}
}
