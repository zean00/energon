// Command eybond-relay runs the lightweight, pure-Go asymmetric Eybond TCP
// relay and local Modbus HTTP bridge (drop-in replacement for tproxy_relay.py).
//
// Because host nftables DNAT + SO_ORIGINAL_DST handles redirection, this binary
// requires no root privileges or CAP_NET_ADMIN and runs cleanly as an
// unprivileged systemd service on small machines such as a Raspberry Pi.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/energon-solar/energon/internal/eybondrelay"
)

type dongleMapFlag map[string]string

func (d dongleMapFlag) String() string {
	parts := make([]string, 0, len(d))
	for ip, name := range d {
		parts = append(parts, ip+"="+name)
	}
	return strings.Join(parts, ",")
}

func (d dongleMapFlag) Set(val string) error {
	for _, entry := range strings.Split(val, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		ip, name, ok := strings.Cut(entry, "=")
		ip = strings.TrimSpace(ip)
		name = strings.TrimSpace(name)
		if !ok || ip == "" || name == "" {
			return fmt.Errorf("expected IP=NAME (e.g. 192.168.110.4=I1), got %q", entry)
		}
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("invalid dongle IP %q", ip)
		}
		d[ip] = name
	}
	return nil
}

func main() {
	def := eybondrelay.DefaultConfig()
	if envDir := os.Getenv("RELAY_LOGDIR"); envDir != "" {
		def.LogDir = envDir
	}

	listenAddr := flag.String("listen", def.ListenAddr, "TCP listen address for DNAT'd dongle connections")
	apiAddr := flag.String("api", def.APIAddr, "HTTP control API listen address")
	logDir := flag.String("log-dir", def.LogDir, "Directory for <name>.jsonl + heartbeat (empty disables disk logs)")
	bindUpstream := flag.String("bind-upstream", "", "Optional local source IPv4 for upstream cloud connections")
	cloudFallback := flag.String("cloud-fallback", def.CloudFallback, "Fallback cloud host:port when SO_ORIGINAL_DST is unavailable")
	refusePrefix := flag.String("refuse-prefix", strings.Join(def.RefusePrefixes, ","), "Comma-separated destination IPv4 prefixes refused to prevent DNAT loops")
	frameLog := flag.Bool("frame-log", def.FrameLog, "Log every raw Eybond frame (disable with -frame-log=false to reduce SD card writes)")
	frameLogDays := flag.Int("frame-log-days", def.FrameLogDays, "Rotate <name>.jsonl daily and delete archives older than N days (0 = single ever-growing file)")
	injectTimeout := flag.Duration("inject-timeout", def.InjectTimeout, "Timeout waiting for injected read/write reply")
	heartbeat := flag.Duration("heartbeat", def.HeartbeatInterval, "Heartbeat file update interval")

	dongles := dongleMapFlag{}
	flag.Var(dongles, "dongle", "Dongle source IP to name mapping IP=NAME (repeatable or comma-separated, e.g. --dongle 192.168.110.4=I1)")
	flag.Parse()

	if len(dongles) == 0 {
		dongles["192.168.110.4"] = "I1"
		dongles["192.168.110.7"] = "I2"
	}

	var prefixes []string
	for _, p := range strings.Split(*refusePrefix, ",") {
		if p = strings.TrimSpace(p); p != "" {
			prefixes = append(prefixes, p)
		}
	}

	cfg := eybondrelay.Config{
		ListenAddr:        *listenAddr,
		APIAddr:           *apiAddr,
		LogDir:            *logDir,
		DongleNames:       map[string]string(dongles),
		BindUpstreamSrc:   strings.TrimSpace(*bindUpstream),
		CloudFallback:     strings.TrimSpace(*cloudFallback),
		RefusePrefixes:    prefixes,
		FrameLog:          *frameLog,
		FrameLogDays:      *frameLogDays,
		InjectTimeout:     *injectTimeout,
		HeartbeatInterval: *heartbeat,
	}

	relay := eybondrelay.New(cfg)
	defer relay.Close()

	ln, err := net.Listen("tcp4", cfg.ListenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", cfg.ListenAddr, err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	go relay.RunHeartbeat(ctx)

	apiSrv := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           relay.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := apiSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("api server error: %v", err)
			cancel()
		}
	}()

	go func() {
		<-ctx.Done()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = apiSrv.Shutdown(shutCtx)
	}()

	log.Printf("eybond-relay listening %s, api %s, upstream_src=%q, dongles=%v, logdir=%q, frame_log=%v, frame_log_days=%d",
		cfg.ListenAddr, cfg.APIAddr, cfg.BindUpstreamSrc, cfg.DongleNames, cfg.LogDir, cfg.FrameLog, cfg.FrameLogDays)

	if err := relay.ServeTCP(ctx, ln); err != nil {
		log.Fatalf("tcp relay error: %v", err)
	}
}
