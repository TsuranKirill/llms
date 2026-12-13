package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/TsuranKirill/llms/internal/app"
	"github.com/TsuranKirill/llms/internal/web"
)

var version = "5.0.0"

func defaultRootDir() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	return filepath.Dir(exe)
}

func main() {
	var (
		dir         string
		addr        string
		openBrowser bool
		showVersion bool
	)
	defaultAddr := os.Getenv("LLMS_WEB_ADDR")
	if defaultAddr == "" {
		defaultAddr = app.DefaultWebAddr
	}
	flag.StringVar(&dir, "dir", defaultRootDir(), "корневая папка LLMS (с профилями vast/ и quickpod/)")
	flag.StringVar(&addr, "addr", defaultAddr, "адрес веб-панели (по умолчанию 127.0.0.1:17840)")
	flag.BoolVar(&openBrowser, "open", false, "открыть веб-панель в браузере после запуска")
	flag.BoolVar(&showVersion, "version", false, "показать версию и выйти")
	flag.Parse()

	if showVersion {
		fmt.Printf("llmsd %s\n", version)
		return
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		log.Fatalf("llmsd: %v", err)
	}

	if live := app.ProbeDaemon(absDir); live != nil {
		url := "http://" + live.Addr
		log.Printf("llmsd уже запущен (PID %d, %s)", live.PID, url)
		if openBrowser {
			_ = app.OpenTarget(url)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hub := app.NewHub(absDir, version)
	hub.SetOnClose(stop)

	srv, err := web.NewServer(hub, addr, stop)
	if err != nil {
		log.Fatalf("llmsd: %v", err)
	}
	if err := srv.Start(); err != nil {
		log.Fatalf("llmsd: не удалось открыть %s: %v", addr, err)
	}
	if err := hub.Start(ctx); err != nil {
		_ = srv.Close(context.Background())
		log.Fatalf("llmsd: %v", err)
	}

	url := "http://" + srv.Addr()
	log.Printf("llmsd %s запущен: %s (PID %d, каталог %s)", version, url, os.Getpid(), absDir)
	if openBrowser {
		_ = app.OpenTarget(url)
	}

	<-ctx.Done()
	log.Print("llmsd: завершаю работу…")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Close(shutCtx)
	hub.Stop()
	log.Print("llmsd: остановлен")
}
