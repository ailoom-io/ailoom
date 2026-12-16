package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/ailoom-io/ailoom/internal/agent"
	"github.com/ailoom-io/ailoom/internal/config"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "join" {
		runJoin(os.Args[2:])
		return
	}

	cfgPath := flag.String("config", "configs/agent.example.json", "path to agent config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("ailoom-agent", agent.Version)
		return
	}

	cfg, err := config.LoadAgentConfig(*cfgPath)
	if err != nil {
		log.Fatalf("load config failed: %v", err)
	}
	runAgent(cfg)
}

func runJoin(args []string) {
	fs := flag.NewFlagSet("join", flag.ExitOnError)
	hubURL := fs.String("hub", "", "Hub HTTP URL (e.g. http://192.168.1.10:9800)")
	token := fs.String("token", "", "One-time enrollment token from Hub UI")
	nodeID := fs.String("node-id", "", "Node ID (defaults to local hostname)")
	grpcAddr := fs.String("grpc", "", "Optional Hub gRPC address override (host:port)")
	serverName := fs.String("server-name", "", "Optional TLS server_name override")
	cfgPath := fs.String("config", "configs/agent.json", "Output agent config file path")
	certDir := fs.String("cert-dir", "certs", "Output directory for mTLS certificates")
	role := fs.String("role", "", "Optional node role override (edge|cloud)")
	detect := fs.Bool("detect", true, "Auto-detect local LM Studio, Ollama, and NVIDIA GPU presets")
	runNow := fs.Bool("run", false, "Start ailoom-agent immediately after enrollment")
	force := fs.Bool("force", false, "Overwrite existing config file if present")
	insecureHTTP := fs.Bool("insecure-http", false, "Skip TLS verification when connecting to an HTTPS Hub during enroll")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := agent.Enroll(ctx, agent.EnrollOptions{
		HubURL:       *hubURL,
		Token:        *token,
		NodeID:       *nodeID,
		GRPCAddr:     *grpcAddr,
		ServerName:   *serverName,
		ConfigPath:   *cfgPath,
		CertDir:      *certDir,
		Role:         *role,
		DetectLocal:  *detect,
		Force:        *force,
		InsecureHTTP: *insecureHTTP,
	})
	if err != nil {
		log.Fatalf("enroll failed: %v", err)
	}

	fmt.Printf("Enrolled node %q successfully!\n", res.NodeID)
	fmt.Printf("  Hub gRPC : %s (tls=%s)\n", res.HubAddr, res.TLSMode)
	fmt.Printf("  Config   : %s\n", res.ConfigPath)
	if res.TLSMode != "insecure" {
		fmt.Printf("  Certs    : %s/{ca.crt,agent.crt,agent.key}\n", res.CertDir)
	}
	if len(res.Config.AIBackends) > 0 {
		fmt.Printf("  Detected : %d local inference backend(s)\n", len(res.Config.AIBackends))
	}

	if *runNow {
		fmt.Println("Starting ailoom-agent...")
		runAgent(res.Config)
		return
	}
	fmt.Printf("\nNext step:\n  ./ailoom-agent -config %s\n  # or with systemd:\n  sudo systemctl enable --now ailoom-agent\n", res.ConfigPath)
}

func runAgent(cfg *config.AgentConfig) {
	ag, err := agent.New(cfg)
	if err != nil {
		log.Fatalf("init agent failed: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := ag.Run(ctx); err != nil {
		log.Fatalf("agent exited with error: %v", err)
	}
}
