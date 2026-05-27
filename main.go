// pve-drs: A VMware DRS-like distributed resource scheduler for Proxmox VE.
//
// This daemon runs on every node in a Proxmox cluster. It uses leader election
// (via flock on the shared /etc/pve filesystem) to ensure only ONE node at a time
// performs balance checks. If the leader goes down, another node will automatically
// acquire the lock and take over.
//
// Every interval (default 60s), the leader queries the Proxmox API for cluster-wide
// resource usage, calculates standard deviation of CPU and memory across nodes,
// and if imbalance exceeds configured thresholds, live-migrates VMs/CTs from the
// most loaded node to the least loaded node.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/graymond/pve-drs/internal/balancer"
	"github.com/graymond/pve-drs/internal/config"
	"github.com/graymond/pve-drs/internal/leader"
	"github.com/graymond/pve-drs/internal/proxmox"
)

func main() {
	// Parse command-line flags. The only flag is --config to specify
	// the path to the YAML configuration file.
	configPath := flag.String("config", "/etc/pve-drs/config.yaml", "path to configuration file")
	flag.Parse()

	// Load and parse configuration from YAML file.
	// This sets all tuning parameters: thresholds, cooldowns, exclusions, etc.
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	// Get this node's hostname - used to identify the leader in the lock file.
	hostname, err := os.Hostname()
	if err != nil {
		log.Fatalf("failed to get hostname: %v", err)
	}

	log.Printf("pve-drs starting on %s", hostname)

	// Create a cancellable context for graceful shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Listen for SIGINT (Ctrl+C) and SIGTERM (systemd stop) to shut down cleanly.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Initialize the three core components:
	// 1. Elector - handles leader election via file locking on shared pmxcfs
	// 2. Client  - talks to the Proxmox REST API to get node/VM stats and trigger migrations
	// 3. Balancer - implements the balance algorithm (stddev-based imbalance detection)
	elector := leader.New(cfg.LeaderLockPath, hostname)
	client := proxmox.NewClient(cfg.API)
	bal := balancer.New(cfg.Balance, client)

	// Start the periodic ticker. Every tick, we check if we're the leader,
	// and if so, run the balance logic.
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	log.Printf("balance loop interval: %s, cpu threshold stddev: %.2f, mem threshold stddev: %.2f",
		cfg.Interval, cfg.Balance.CPUStdDevThreshold, cfg.Balance.MemStdDevThreshold)

	// Main event loop - runs forever until a shutdown signal is received.
	for {
		select {
		case <-sigCh:
			// Graceful shutdown on SIGINT/SIGTERM
			log.Println("shutting down")
			cancel()
			return

		case <-ticker.C:
			// On each tick, attempt to become leader. If we can't acquire the lock,
			// another node already holds it - just skip and try again next tick.
			if !elector.IsLeader() {
				continue
			}

			// We are the leader - run the balance check.
			log.Println("running balance check (I am leader)")
			if err := bal.Run(ctx); err != nil {
				log.Printf("balance error: %v", err)
			}
		}
	}
}
