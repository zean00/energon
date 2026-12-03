// Command energon runs the multi-brand solar inverter controller and web dashboard.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/energon-solar/energon/drivers/mock"
	_ "github.com/energon-solar/energon/drivers/zamdon"
	"github.com/energon-solar/energon/internal/config"
	"github.com/energon-solar/energon/internal/controller"
	"github.com/energon-solar/energon/internal/server"
	"github.com/energon-solar/energon/pkg/driver"
)

func main() {
	cfgPath := flag.String("config", "", "Path to energon.json config file (defaults to mock demo if omitted)")
	dataDir := flag.String("data-dir", "", "Override runtime data directory")
	listen := flag.String("listen", "", "Override HTTP listen address (e.g. :5027)")
	listDrivers := flag.Bool("list-drivers", false, "Print registered inverter drivers and exit")
	flag.Parse()

	if *listDrivers {
		for _, name := range driver.List() {
			fmt.Println(name)
		}
		return
	}

	var (
		cfg config.Config
		err error
	)
	if *cfgPath != "" {
		cfg, err = config.Load(*cfgPath)
		if err != nil {
			log.Fatalf("load config %s: %v", *cfgPath, err)
		}
	} else {
		cfg = config.DefaultMock()
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	ctrl, err := controller.New(cfg)
	if err != nil {
		log.Fatalf("init controller: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	go ctrl.Run(ctx)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           server.New(ctrl),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("energon listening on %s (data=%s, inverters=%v, drivers=%v)",
		cfg.Listen, cfg.DataDir, ctrl.InverterIDs(), driver.List())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "http server error: %v\n", err)
		os.Exit(1)
	}
}
