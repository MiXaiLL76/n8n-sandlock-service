// Command daemon is the sandbox-daemon. It is the first process of every
// sandbox and serves exec and file operations to the service.
package main

import (
	"flag"
	"log/slog"
	"os"

	"github.com/mixaill76/n8n-sandlock-service/internal/daemon"
	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
	"github.com/mixaill76/n8n-sandlock-service/internal/logging"
)

func main() {
	listenAddr := flag.String("listen-addr", ":8081", "TCP address to listen on, or unix:<path> for a Unix socket")
	flag.Parse()

	var logLevel slog.LevelVar
	logLevel.Set(slog.LevelInfo)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: &logLevel}))
	slog.SetDefault(logger)

	if v := envvar.Get("SANDBOX_DAEMON_LOG_LEVEL"); v != "" {
		lvl, err := logging.ParseLevel(v)
		if err != nil {
			slog.Error("SANDBOX_DAEMON_LOG_LEVEL", "error", err)
			os.Exit(1)
		}
		logLevel.Set(lvl)
	}

	execCfg, err := daemon.LoadExecConfig()
	if err != nil {
		slog.Error("invalid daemon configuration", "error", err)
		os.Exit(1)
	}

	slog.Info("daemon starting", "listen_addr", *listenAddr)

	if err := daemon.Run(*listenAddr, execCfg); err != nil {
		slog.Error("daemon exited with error", "error", err)
		os.Exit(1)
	}

	slog.Info("daemon stopped")
}
