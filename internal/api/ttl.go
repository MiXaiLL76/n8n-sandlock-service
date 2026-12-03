package api

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/registry"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

// runnerLifecycleBudget bounds each runner call of the sweeper: the budget of
// the runtime plus a margin. An abandoned call is retried next sweep; the
// runner finishes it regardless, and stop/delete are idempotent. Var so tests
// can shrink it.
var runnerLifecycleBudget = runnerruntime.TransitionBudget + time.Minute

// LogIdleSweepConfig logs whether the idle sweeper runs and with which settings.
func LogIdleSweepConfig(cfg *config.APIConfig) {
	if cfg.IdleStopAfter <= 0 && cfg.IdleDeleteAfter <= 0 {
		slog.Info("idle sandbox sweeper disabled")
		return
	}
	slog.Info("idle sandbox sweeper enabled",
		"idle_stop_after", formatIdleDur(cfg.IdleStopAfter),
		"idle_delete_after", formatIdleDur(cfg.IdleDeleteAfter),
		"idle_delete_safety_buffer", cfg.IdleDeleteSafetyBuffer.String(),
		"activity_lag", activityLag(cfg).String(),
		"max_response_activity", maxResponseActivity(cfg).String(),
		"orphan_reap_buffer", orphanReapBuffer(cfg).String(),
		"sweep_interval", cfg.IdleSweepInterval.String(),
		"sweep_concurrency", sweepConcurrency(cfg))
}

func sweepConcurrency(cfg *config.APIConfig) int {
	if cfg == nil || cfg.IdleSweepConcurrency <= 0 {
		return 1
	}
	return cfg.IdleSweepConcurrency
}

func formatIdleDur(d time.Duration) string {
	if d <= 0 {
		return "off"
	}
	return d.String()
}

func orphanReapBuffer(cfg *config.APIConfig) time.Duration {
	if cfg == nil || cfg.OrphanReapBuffer <= 0 {
		return 5 * time.Minute
	}
	return cfg.OrphanReapBuffer
}

func logSandboxStopped(sandboxID, runnerID, reason string) {
	args := []any{"sandbox_id", sandboxID, "reason", reason}
	if runnerID != "" {
		args = append(args, "runner_id", runnerID)
	}
	slog.Info("sandbox stopped", args...)
}

func logSandboxDeleted(sandboxID, runnerID, reason string) {
	args := []any{"sandbox_id", sandboxID, "reason", reason}
	if runnerID != "" {
		args = append(args, "runner_id", runnerID)
	}
	slog.Info("sandbox deleted", args...)
}

// sweeperStore is the store of the idle sweeper.
type sweeperStore interface {
	ListForIdleReapDelete(cutoff int64) ([]*store.SandboxRecord, error)
	ListForIdleReapStop(cutoff int64, ephemeral bool) ([]*store.SandboxRecord, error)
	GetAnyKind(id string) (*store.SandboxRecord, error)
	UpdateStatus(id, status string) error
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// StartIdleSweeper runs periodic stop/delete for idle sandboxes until ctx is done.
func StartIdleSweeper(ctx context.Context, s sweeperStore, reg registry.RunnerRegistry, control SandboxControl, cfg *config.APIConfig) {
	if cfg.IdleStopAfter <= 0 && cfg.IdleDeleteAfter <= 0 {
		return
	}
	interval := cfg.IdleSweepInterval
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = sweepIdleSandboxes(ctx, s, reg, control, cfg, time.Now())
			}
		}
	}()
}

// sweepIdleSandboxes runs one pass of every sweep the config enables.
func sweepIdleSandboxes(ctx context.Context, s sweeperStore, reg registry.RunnerRegistry, control SandboxControl, cfg *config.APIConfig, now time.Time) error {
	if cfg.IdleStopAfter > 0 {
		sweepIdleStopSandboxes(ctx, s, reg, control, cfg, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cfg.IdleDeleteAfter > 0 {
		sweepIdleDeleteSandboxes(ctx, s, reg, control, cfg, now)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ephemeralIdleWindow(cfg) > 0 {
		sweepEphemeralSandboxes(ctx, s, reg, control, cfg, now)
	}
	return nil
}

// ephemeralIdleWindow is how long an ephemeral sandbox may idle before deletion:
// the idle-stop window, or the idle-delete window when idle stop is disabled.
// Both the request-path fence and sweepEphemeralSandboxes use it.
func ephemeralIdleWindow(cfg *config.APIConfig) time.Duration {
	if cfg.IdleStopAfter > 0 {
		return cfg.IdleStopAfter
	}
	return cfg.IdleDeleteAfter
}

func orphanReapDue(reg registry.RunnerRegistry, runnerID string, cfg *config.APIConfig, now time.Time) bool {
	if runnerID == "" {
		return false
	}
	return reg.GoneLongEnough(runnerID, orphanReapBuffer(cfg), now)
}

func reapOrphanSandbox(s sweeperStore, rec *store.SandboxRecord, runnerID string) {
	if err := s.Delete(rec.ID); err != nil {
		slog.Error("idle orphan reap store failed", "sandbox_id", rec.ID, "runner_id", runnerID, "err", err)
		return
	}
	logSandboxDeleted(rec.ID, runnerID, "orphan")
}

func withLockedSandbox(ctx context.Context, s sweeperStore, id string, fn func(*store.SandboxRecord)) error {
	unlock, err := s.LockSandbox(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	rec, err := s.GetAnyKind(id)
	if err != nil {
		return err
	}
	if rec != nil {
		fn(rec)
	}
	return nil
}

// sweepAction runs under the sandbox lock with the record re-read.
type sweepAction func(ctx context.Context, rec *store.SandboxRecord) (acted bool, err error)

type sweepStats struct {
	candidates, acted, failed int
}

// sweepConcurrently runs act over records, sweepConcurrency(cfg) at a time.
func sweepConcurrently(ctx context.Context, s sweeperStore, cfg *config.APIConfig, phase string, records []*store.SandboxRecord, act sweepAction) sweepStats {
	start := time.Now()
	stats := sweepStats{candidates: len(records)}
	var statsMutex sync.Mutex
	// Go blocks while the group is full, so the records wait in order.
	group := new(errgroup.Group)
	group.SetLimit(sweepConcurrency(cfg))
	for _, rec := range records {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			var acted bool
			var actErr error
			lockErr := withLockedSandbox(ctx, s, rec.ID, func(fresh *store.SandboxRecord) {
				acted, actErr = act(ctx, fresh)
			})

			statsMutex.Lock()
			defer statsMutex.Unlock()
			switch {
			case lockErr != nil:
				if ctx.Err() == nil {
					slog.Error("idle sweep lock or refresh failed", "phase", phase, "sandbox_id", rec.ID, "err", lockErr)
				}
				stats.failed++
			case actErr != nil:
				stats.failed++
			case acted:
				stats.acted++
			}
			return nil
		})
	}
	_ = group.Wait()

	if stats.candidates > 0 {
		slog.Info("idle sweep phase done",
			"phase", phase,
			"candidates", stats.candidates,
			"acted", stats.acted,
			"failed", stats.failed,
			"elapsed", time.Since(start).String())
	}
	return stats
}

// deleteIdleSandbox deletes rec on the runner, then in the store. Callers hold
// the sandbox lock. Any failure leaves the row in place so the next sweep retries.
func deleteIdleSandbox(ctx context.Context, s sweeperStore, reg registry.RunnerRegistry, control SandboxControl, cfg *config.APIConfig, rec *store.SandboxRecord, now time.Time, reason string) (bool, error) {
	if orphanReapDue(reg, rec.RunnerID, cfg, now) {
		reapOrphanSandbox(s, rec, rec.RunnerID)
		return true, nil
	}
	callCtx, cancel := context.WithTimeout(ctx, runnerLifecycleBudget)
	err := control.DeleteSandbox(callCtx, rec.ID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("idle delete failed", "sandbox_id", rec.ID, "reason", reason, "err", err)
		}
		return false, err
	}
	if err := s.Delete(rec.ID); err != nil {
		slog.Error("idle delete store failed", "sandbox_id", rec.ID, "reason", reason, "err", err)
		return false, err
	}
	logSandboxDeleted(rec.ID, rec.RunnerID, reason)
	return true, nil
}

// idleSeconds converts an idle window or buffer to whole seconds, rounding up so
// that nothing acts before the configured duration has fully elapsed and a
// sub-second safety buffer does not truncate to none.
func idleSeconds(d time.Duration) int64 {
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++ // ceil without d+time.Second overflowing near math.MaxInt64
	}
	return secs
}

// deleteActivityLag is what the delete sweeps add to their window: the request
// path fences a sandbox one activity lag after the window, and a request let
// through just before the fence can take another lag to be written.
func deleteActivityLag(cfg *config.APIConfig) int64 {
	return 2 * idleSeconds(activityLag(cfg))
}

func sweepIdleDeleteSandboxes(ctx context.Context, s sweeperStore, reg registry.RunnerRegistry, control SandboxControl, cfg *config.APIConfig, now time.Time) sweepStats {
	deleteCutoff := now.Unix() - idleSeconds(cfg.IdleDeleteAfter) - deleteActivityLag(cfg) - idleSeconds(cfg.IdleDeleteSafetyBuffer)

	records, err := s.ListForIdleReapDelete(deleteCutoff)
	if err != nil {
		slog.Error("idle sweep list delete candidates failed", "err", err)
		return sweepStats{}
	}

	return sweepConcurrently(ctx, s, cfg, "delete", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Status != "stopped" || rec.LastActiveAt > deleteCutoff {
			return false, nil
		}
		return deleteIdleSandbox(ctx, s, reg, control, cfg, rec, now, "idle")
	})
}

// sweepEphemeralSandboxes deletes running ephemeral sandboxes idle past their
// window, twice the activity lag and the safety buffer. The request path
// already refuses them past the window and one lag, so the fence is up before
// the irreversible delete.
func sweepEphemeralSandboxes(ctx context.Context, s sweeperStore, reg registry.RunnerRegistry, control SandboxControl, cfg *config.APIConfig, now time.Time) sweepStats {
	cutoff := now.Unix() - idleSeconds(ephemeralIdleWindow(cfg)) - deleteActivityLag(cfg) - idleSeconds(cfg.IdleDeleteSafetyBuffer)

	records, err := s.ListForIdleReapStop(cutoff, true)
	if err != nil {
		slog.Error("idle sweep list ephemeral candidates failed", "err", err)
		return sweepStats{}
	}

	return sweepConcurrently(ctx, s, cfg, "ephemeral", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Status != "running" || rec.LastActiveAt > cutoff {
			return false, nil
		}
		return deleteIdleSandbox(ctx, s, reg, control, cfg, rec, now, "ephemeral")
	})
}

func sweepIdleStopSandboxes(ctx context.Context, s sweeperStore, reg registry.RunnerRegistry, control SandboxControl, cfg *config.APIConfig, now time.Time) sweepStats {
	stopCutoff := now.Unix() - idleSeconds(cfg.IdleStopAfter) - idleSeconds(activityLag(cfg))

	records, err := s.ListForIdleReapStop(stopCutoff, false)
	if err != nil {
		slog.Error("idle sweep list stop candidates failed", "err", err)
		return sweepStats{}
	}

	return sweepConcurrently(ctx, s, cfg, "stop", records, func(ctx context.Context, rec *store.SandboxRecord) (bool, error) {
		if rec.Status != "running" || rec.LastActiveAt > stopCutoff {
			return false, nil
		}
		if orphanReapDue(reg, rec.RunnerID, cfg, now) {
			reapOrphanSandbox(s, rec, rec.RunnerID)
			return true, nil
		}
		callCtx, cancel := context.WithTimeout(ctx, runnerLifecycleBudget)
		err := control.StopSandbox(callCtx, rec.ID)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("idle stop failed", "sandbox_id", rec.ID, "err", err)
			}
			return false, err
		}
		if err := s.UpdateStatus(rec.ID, "stopped"); err != nil {
			slog.Error("idle stop status update failed", "sandbox_id", rec.ID, "err", err)
			return false, err
		}
		logSandboxStopped(rec.ID, rec.RunnerID, "idle")
		return true, nil
	})
}
