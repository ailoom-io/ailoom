package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func main() {
	cfgPath := flag.String("config", "configs/hub.example.json", "path to hub config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	initCerts := flag.Bool("init-certs", false, "generate self-signed CA, hub, and agent mTLS certificates")
	certsDir := flag.String("certs-dir", "certs", "output directory for -init-certs")
	hubHosts := flag.String("hub-hosts", "hub.ailoom.local,localhost,127.0.0.1", "comma-separated DNS names and IPs for hub cert")
	nodeID := flag.String("node-id", "edge-gpu-01", "client certificate CommonName for initial agent cert")
	flag.Parse()

	if *showVersion {
		fmt.Println("ailoom-hub", hub.Version)
		return
	}

	if *initCerts {
		if err := runInitCerts(*certsDir, *hubHosts, *nodeID); err != nil {
			log.Fatalf("init-certs failed: %v", err)
		}
		return
	}

	cfg, err := config.LoadHubConfig(*cfgPath)
	if err != nil {
		log.Fatalf("load config failed: %v", err)
	}

	srv, err := hub.New(cfg)
	if err != nil {
		log.Fatalf("init hub failed: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := srv.Run(ctx); err != nil {
		log.Fatalf("hub exited with error: %v", err)
	}
}

func runInitCerts(outDir, hostsCSV, nodeID string) error {
	if err := os.MkdirAll(outDir, 0700); err != nil {
		return fmt.Errorf("create certs dir: %w", err)
	}

	ca, err := security.GenerateSelfSignedCA("AILoom Root CA", 10*365*24*time.Hour)
	if err != nil {
		return err
	}

	var dnsNames []string
	var ips []net.IP
	for _, raw := range strings.Split(hostsCSV, ",") {
		h := strings.TrimSpace(raw)
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			ips = append(ips, ip)
		} else {
			dnsNames = append(dnsNames, h)
		}
	}

	hubCert, err := security.IssueLeafCert(ca, "ailoom-hub", dnsNames, ips, true, 365*24*time.Hour)
	if err != nil {
		return err
	}
	agentCert, err := security.IssueLeafCert(ca, nodeID, nil, nil, false, 365*24*time.Hour)
	if err != nil {
		return err
	}

	files := []struct {
		name string
		data []byte
		perm os.FileMode
	}{
		{"ca.crt", ca.CertPEM, 0644},
		{"ca.key", ca.KeyPEM, 0600},
		{"hub.crt", hubCert.CertPEM, 0644},
		{"hub.key", hubCert.KeyPEM, 0600},
		{"agent.crt", agentCert.CertPEM, 0644},
		{"agent.key", agentCert.KeyPEM, 0600},
	}
	for _, f := range files {
		p := filepath.Join(outDir, f.name)
		if err := os.WriteFile(p, f.data, f.perm); err != nil {
			return fmt.Errorf("write %s: %w", p, err)
		}
	}

	fmt.Printf("Generated mTLS certificates in %s:\n", outDir)
	fmt.Printf("  CA:    %s, %s\n", filepath.Join(outDir, "ca.crt"), filepath.Join(outDir, "ca.key"))
	fmt.Printf("  Hub:   %s, %s (hosts: %s)\n", filepath.Join(outDir, "hub.crt"), filepath.Join(outDir, "hub.key"), hostsCSV)
	fmt.Printf("  Agent: %s, %s (node: %s)\n", filepath.Join(outDir, "agent.crt"), filepath.Join(outDir, "agent.key"), nodeID)
	return nil
}
