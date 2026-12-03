// Command sandbox-service runs the whole sandbox service in one process: the
// tenant-facing REST API, the idle sweeper and the runner that keeps the
// sandboxes. A sandbox is a sandlock process sandbox, so the service needs no
// container runtime and no privileges.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/mixaill76/n8n-sandlock-service/internal/api"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/registry"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/runnerctl"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	"github.com/mixaill76/n8n-sandlock-service/internal/envvar"
	"github.com/mixaill76/n8n-sandlock-service/internal/inprocess"
	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
	"github.com/mixaill76/n8n-sandlock-service/internal/obs"
	"github.com/mixaill76/n8n-sandlock-service/internal/runner"
	runnerconfig "github.com/mixaill76/n8n-sandlock-service/internal/runner/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/runner/cordon"
	sandlockruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime/sandlock"
)

const (
	// The API stores these with each sandbox. They name the runner of the
	// process; nothing connects to them.
	localRunnerID          = "local"
	localRunnerHTTPBaseURL = "http://runner.local"
	localRunnerControlAddr = "local"

	// localRunnerHeartbeat keeps the runner fresh in the registry of the API,
	// which drops a runner it did not hear from.
	localRunnerHeartbeat = 5 * time.Second

	shutdownTimeout = 30 * time.Second
)

func main() {
	var logLevel slog.LevelVar
	logLevel.Set(slog.LevelInfo)
	slog.SetDefault(slog.New(obs.TraceHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: &logLevel}))))

	if err := run(&logLevel); err != nil {
		slog.Error("sandbox service failed", "error", err)
		os.Exit(1)
	}
	slog.Info("sandbox service stopped")
}

func run(logLevel *slog.LevelVar) error {
	cfg, err := config.LoadLocalAPI()
	if err != nil {
		return err
	}
	logLevel.Set(cfg.LogLevel)
	if cfg.Store != config.StoreSQLite {
		return errors.New("SANDBOX_API_STORE must be sqlite: the service has one process")
	}
	runnerConfig, err := runnerconfig.LoadLocal()
	if err != nil {
		return err
	}
	// The API knows the runner by this ID, also for cordon calls.
	runnerConfig.RunnerID = localRunnerID
	// One data dir is enough: the database and the sandboxes are in it.
	if envvar.Get("SANDBOX_RUNNER_DATA_DIR") == "" {
		runnerConfig.DataDir = cfg.DataDir
	}
	runtimeConfig, err := sandlockruntime.LoadConfig(runnerConfig.DataDir, runnerConfig.CapacityTotal)
	if err != nil {
		return err
	}
	runtimeConfig.ServicePorts = servicePorts(cfg.ListenAddr, cfg.MetricsListenAddr)

	if info, err := os.Stat(cfg.DataDir); err != nil || !info.IsDir() {
		return errors.New("data dir " + cfg.DataDir + " is not a directory")
	}
	databasePath := filepath.Join(cfg.DataDir, "api.db")
	sandboxStore, err := store.NewSQLite(databasePath, cfg.SQLiteWAL)
	if err != nil {
		return err
	}
	defer sandboxStore.Close()
	slog.Info("using sqlite store", "path", databasePath, "wal", cfg.SQLiteWAL)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// A service that cannot confine sandboxes does not start: there is no
	// mode without isolation.
	runtime := sandlockruntime.New(runtimeConfig)
	runtime.Prepare(ctx)
	if err := runtime.Ready(ctx); err != nil {
		return err
	}
	removeUnknownSandboxes(ctx, runtime, sandboxStore)

	// The runner is reached through an in-process listener, not a port.
	runnerRecorder := metrics.NewRunnerRecorder(runnerConfig.MetricsEnabled)
	cordonState := cordon.New()
	runnerListener := inprocess.NewListener()
	runnerServer := &http.Server{
		Handler:           runner.NewRouter(runtime, runnerConfig, runnerRecorder),
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // off: exec responses are streams
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		if err := runnerServer.Serve(runnerListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("runner server", "error", err)
		}
	}()
	runnerctl.UseLocal(&runner.SandboxControlGRPC{Runtime: runtime, Cfg: runnerConfig, Rec: runnerRecorder, Cordon: cordonState})

	runners := registry.NewMemory(cfg.HeartbeatGrace)
	registerLocalRunner(ctx, runners, runtime, cordonState)
	go func() {
		ticker := time.NewTicker(localRunnerHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				registerLocalRunner(ctx, runners, runtime, cordonState)
			}
		}
	}()

	recorder := metrics.NewAPIRecorder(cfg.MetricsEnabled)
	if recorder.Enabled() {
		recorder.SetActiveSandboxes(func() float64 {
			count, err := sandboxStore.Count(store.KindFilter(store.AllKinds()...))
			if err != nil {
				slog.Warn("metrics: count sandboxes", "error", err)
				return 0
			}
			return float64(count)
		})
		recorder.SetRunnersRegistered(func() float64 { return float64(runners.Len()) })
		slog.Info("metrics endpoint enabled", "path", "/metrics", "addr", cfg.ResolvedMetricsListenAddr())
	}

	api.LogIdleSweepConfig(cfg)
	sweepContext, cancelSweep := context.WithCancel(context.Background())
	defer cancelSweep()
	api.StartIdleSweeper(sweepContext, sandboxStore, runners, cfg, nil)

	// Stopped after the HTTP server has drained, so open streams count until
	// then. On stop it writes the activity it has collected one more time.
	activity := api.NewActivityRecorder(sandboxStore, cfg)
	activityContext, cancelActivity := context.WithCancel(context.Background())
	defer cancelActivity()
	activityDone := make(chan struct{})
	go func() {
		defer close(activityDone)
		activity.Run(activityContext)
	}()

	// The idle timeout is below that of the runner server, so the client
	// never picks a connection that the server is closing.
	runnerTransport := &http.Transport{DialContext: runnerListener.Dial, MaxIdleConnsPerHost: 64, IdleConnTimeout: 60 * time.Second}
	handler, err := api.NewGatewayRouter(sandboxStore, cfg, runners, recorder, activity, api.WithRunnerTransport(runnerTransport))
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // off: exec responses are streams
		IdleTimeout:       120 * time.Second,
	}
	metricsServer, metricsListener, err := newMetricsServer(cfg, recorder)
	if err != nil {
		return err
	}

	// One slot for each listener, so a second failure does not block.
	serverErrors := make(chan error, 2)
	go func() {
		slog.Info("api listening", "addr", cfg.ListenAddr, "max_inflight_per_tenant", cfg.MaxInflightPerTenant)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()
	if metricsServer != nil {
		go func() {
			slog.Info("metrics listening", "addr", cfg.MetricsListenAddr, "path", "/metrics")
			if err := metricsServer.Serve(metricsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErrors <- err
			}
		}()
	}

	var errServe error
	select {
	case <-ctx.Done():
		slog.Info("received signal, shutting down")
	case errServe = <-serverErrors:
	}
	cancelSweep()

	shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownContext); err != nil {
		slog.Error("api graceful shutdown failed", "error", err)
	}
	cancelActivity()
	select {
	case <-activityDone:
	case <-shutdownContext.Done():
	}
	runnerTransport.CloseIdleConnections()
	if err := runnerServer.Shutdown(shutdownContext); err != nil {
		slog.Error("runner graceful shutdown failed", "error", err)
	}
	_ = runnerListener.Close()
	if metricsServer != nil {
		if err := metricsServer.Shutdown(shutdownContext); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			slog.Error("metrics graceful shutdown failed", "error", err)
		}
	}

	// A new deadline: a long drain can use up the first one, and the
	// sandboxes must still be stopped.
	stopContext, cancelStop := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelStop()
	runtime.Shutdown(stopContext)
	return errServe
}

// servicePorts returns the ports of the listen addresses that are set.
func servicePorts(listenAddresses ...string) []uint16 {
	var ports []uint16
	for _, address := range listenAddresses {
		_, portText, err := net.SplitHostPort(address)
		if err != nil {
			continue
		}
		port, err := strconv.ParseUint(portText, 10, 16)
		if err != nil || port == 0 || slices.Contains(ports, uint16(port)) {
			continue
		}
		ports = append(ports, uint16(port))
	}
	return ports
}

// registerLocalRunner writes the state of the runner of this process into the
// registry the API places sandboxes from.
func registerLocalRunner(ctx context.Context, runners registry.RunnerRegistry, runtime *sandlockruntime.Runtime, cordonState *cordon.State) {
	capacity, err := runtime.Capacity(ctx)
	healthy := err == nil && runtime.Ready(ctx) == nil
	runners.Upsert(localRunnerID, localRunnerHTTPBaseURL, localRunnerControlAddr,
		healthy, cordonState.Cordoned(), capacity.Total, capacity.Used, capacity.Stopped)
}

// removeUnknownSandboxes deletes the sandboxes on disk that the store does not
// know. A create that the service did not finish leaves one.
func removeUnknownSandboxes(ctx context.Context, runtime *sandlockruntime.Runtime, sandboxStore store.SandboxStore) {
	ids := runtime.SandboxIDs()
	if len(ids) == 0 {
		return
	}
	// An empty store with sandboxes on disk is more likely a lost database
	// than that many unfinished creates. The files stay for the operator.
	if known, err := sandboxStore.Count(store.KindFilter(store.AllKinds()...)); err != nil || known == 0 {
		slog.Warn("the store knows no sandbox but the data dir has some; they are not removed", "sandboxes", len(ids), "error", err)
		return
	}
	for _, id := range ids {
		record, err := sandboxStore.GetAnyKind(id)
		if err != nil {
			slog.Warn("look up sandbox found on disk", "sandbox_id", id, "error", err)
			continue
		}
		if record != nil {
			continue
		}
		slog.Warn("removing a sandbox that the store does not know", "sandbox_id", id)
		if err := runtime.DeleteSandbox(ctx, id); err != nil {
			slog.Warn("remove unknown sandbox", "sandbox_id", id, "error", err)
		}
	}
}
