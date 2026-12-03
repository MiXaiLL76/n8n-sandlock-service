package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
	"github.com/mixaill76/n8n-sandlock-service/internal/obs"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
	"github.com/mixaill76/n8n-sandlock-service/internal/sandboxproxy"
)

// generalSandboxStore is the store of the general sandbox routes.
type generalSandboxStore interface {
	Create(record *store.SandboxRecord) error
	GetAnyKind(id string) (*store.SandboxRecord, error)
	GetGeneralSandbox(id string) (*store.SandboxRecord, error)
	List(f store.SandboxFilter) ([]*store.SandboxRecord, error)
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// sandboxDeleter deletes sandbox records of any kind.
type sandboxDeleter interface {
	Delete(id string) error
}

// tenantGetter reads tenants.
type tenantGetter interface {
	GetTenant(id string) (*store.Tenant, error)
}

// proxyRoute says how sandboxProxyHandler treats a route. The zero value fits
// most routes.
type proxyRoute struct {
	// limitBody caps the request body at cfg.MaxFileBytes, for file uploads.
	limitBody bool
}

// runnerBaseURL is the URL of the HTTP handler of the runner. The host is a
// name only: the transport of the router reaches the runner in the process.
var runnerBaseURL = &url.URL{Scheme: "http", Host: "runner.local"}

// sandboxProxyHandler proxies sandbox routes to the runner.
func sandboxProxyHandler(s generalSandboxStore, cfg *config.APIConfig, transport http.RoundTripper, activity *ActivityRecorder) func(proxyRoute) http.HandlerFunc {
	return func(route proxyRoute) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("id")
			if !isValidUUID(id) {
				writeError(w, http.StatusBadRequest, "invalid sandbox id")
				return
			}

			rec, err := s.GetGeneralSandbox(id)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if rec == nil || !canAccessSandbox(r, rec) {
				writeError(w, http.StatusNotFound, "sandbox not found")
				return
			}

			if isPastIdleDeleteWindow(rec, cfg, time.Now().Unix()) {
				writeError(w, http.StatusNotFound, "sandbox not found")
				return
			}

			fields := obs.FieldsFrom(r.Context())
			fields.Add("sandbox_id", id)

			proxy := newRunnerReverseProxy(transport, runnerResponseHook(s, activity, rec, fields))
			if route.limitBody {
				r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxFileBytes)
			}
			proxy.ServeHTTP(w, r)
		}
	}
}

// runnerResponseHook returns the onResponse of a proxied sandbox request: it
// logs the time to first byte, drops the record of a sandbox the runner no
// longer knows, and otherwise counts the response as activity.
func runnerResponseHook(s sandboxDeleter, activity *ActivityRecorder, rec *store.SandboxRecord, fields *obs.Fields) func(*http.Response) {
	upstreamStart := time.Now()
	return func(resp *http.Response) {
		// Response headers are in, so for a streamed exec this is the time to
		// first byte rather than the full round trip.
		fields.Add("ttfb_ms", time.Since(upstreamStart).Milliseconds())
		if reapSandboxIfRunnerGone(s, rec.ID, resp) {
			return
		}
		trackSandboxActivity(activity, rec, resp)
	}
}

type SandboxResponse struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	CreatedAt    int64  `json:"created_at"`
	LastActiveAt int64  `json:"last_active_at"`
	Ephemeral    bool   `json:"ephemeral"`
	Egress       string `json:"egress"`
	// TenantID is the owning tenant, or store.AdminTenantID for a sandbox
	// created with an admin key. A tenant only ever sees its own id here.
	TenantID string `json:"tenant_id"`
	// Volumes lists the optional volumes a create asked for. The service has
	// no volumes, so none is attached. Only the answer to that create has it.
	Volumes []leftOutVolume `json:"volumes,omitempty"`
}

// requestedVolume is a volume in a create request. Clients written for the
// upstream service send them.
type requestedVolume struct {
	Name      string `json:"name,omitempty"`
	Digest    string `json:"digest,omitempty"`
	MountPath string `json:"mount_path"`
	Optional  bool   `json:"optional,omitempty"`
}

// leftOutVolume tells a client that an optional volume is not in the sandbox,
// in the form the upstream service uses for a volume it did not find.
type leftOutVolume struct {
	Name      string `json:"name,omitempty"`
	Digest    string `json:"digest,omitempty"`
	MountPath string `json:"mount_path"`
	Optional  bool   `json:"optional"`
	Attached  bool   `json:"attached"`
	Reason    string `json:"reason"`
}

// volumeNotFoundReason is the reason of the upstream service for a volume
// that does not exist.
const volumeNotFoundReason = "not_found"

// leaveOutVolumes answers for the volumes of a create request. It fails when
// a volume is not optional: the client needs it, and the service has none.
func leaveOutVolumes(requested []requestedVolume) ([]leftOutVolume, bool) {
	leftOut := make([]leftOutVolume, 0, len(requested))
	for _, volume := range requested {
		if !volume.Optional {
			return nil, false
		}
		leftOut = append(leftOut, leftOutVolume{
			Name: volume.Name, Digest: volume.Digest, MountPath: volume.MountPath,
			Optional: true, Attached: false, Reason: volumeNotFoundReason,
		})
	}
	return leftOut, true
}

type createSandboxRequest struct {
	ID        *string `json:"id"`
	Ephemeral bool    `json:"ephemeral"`
	Egress    *string `json:"egress"` // nil when left out; "" is the default, as on create
	// Volumes is accepted for clients of the upstream service. See
	// leaveOutVolumes.
	Volumes []requestedVolume `json:"volumes"`
}

// maxCreateBodyBytes bounds the body of POST /sandboxes.
const maxCreateBodyBytes = 16 << 10 // 16 KiB

func sandboxResponse(rec *store.SandboxRecord) *SandboxResponse {
	tenantID := rec.TenantID
	if store.IsAdminTenantID(tenantID) {
		// Rows from before tenants exist are backfilled on startup, but keep the
		// wire value canonical regardless of what the store holds.
		tenantID = store.AdminTenantID
	}
	return &SandboxResponse{
		ID:           rec.ID,
		Status:       rec.Status,
		CreatedAt:    rec.CreatedAt,
		LastActiveAt: rec.LastActiveAt,
		Ephemeral:    rec.Ephemeral,
		Egress:       rec.Egress,
		TenantID:     tenantID,
	}
}

// listTenantFilter reads the admin-only `tenant_id` query parameter of
// GET /sandboxes. ok is false when a response has already been written.
func listTenantFilter(w http.ResponseWriter, r *http.Request, role authRole) (tenantID string, ok bool) {
	values := r.URL.Query()["tenant_id"]
	if len(values) == 0 {
		return "", true
	}
	// A tenant key's listing is already scoped to itself; accepting the
	// parameter from it would only offer a way to probe other tenants' ids.
	if role != roleAdmin {
		writeError(w, http.StatusForbidden, "filtering by tenant_id requires an admin API key")
		return "", false
	}
	if len(values) != 1 {
		writeError(w, http.StatusBadRequest, "tenant_id may be given once")
		return "", false
	}
	tenantID = values[0]
	if tenantID == store.AdminTenantID {
		return tenantID, true
	}
	if !isValidUUID(tenantID) {
		writeError(w, http.StatusBadRequest, "invalid tenant_id: expected a tenant UUID or "+store.AdminTenantID)
		return "", false
	}
	return tenantID, true
}

func handleListSandboxes(s generalSandboxStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := authFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		// Explicit per role: a fallthrough here would hand a new role the
		// tenant listing (or, in create, the admin pseudo-tenant).
		if id.Role != roleAdmin && id.Role != roleTenant {
			writeError(w, http.StatusForbidden, "sandbox access requires an admin or tenant API key")
			return
		}
		filter, ok := listTenantFilter(w, r, id.Role)
		if !ok {
			return
		}
		var (
			records []*store.SandboxRecord
			err     error
		)
		f := store.KindFilter(store.KindGeneral)
		switch {
		case id.Role == roleTenant:
			f.TenantID = id.TenantID
		case filter != "":
			f.TenantID = filter
		}
		if id.Role == roleTenant && f.TenantID == "" {
			writeError(w, http.StatusForbidden, "tenant API key without a tenant")
			return
		}
		records, err = s.List(f)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resp := make([]*SandboxResponse, len(records))
		for i, rec := range records {
			resp[i] = sandboxResponse(rec)
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func handleGetSandbox(s generalSandboxStore, cfg *config.APIConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !isValidUUID(id) {
			writeError(w, http.StatusBadRequest, "invalid sandbox id")
			return
		}
		rec, err := s.GetGeneralSandbox(id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rec == nil || !canAccessSandbox(r, rec) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		if isPastIdleDeleteWindow(rec, cfg, time.Now().Unix()) {
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		writeJSON(w, http.StatusOK, sandboxResponse(rec))
	}
}

func isPastIdleDeleteWindow(rec *store.SandboxRecord, cfg *config.APIConfig, now int64) bool {
	if rec == nil {
		return false
	}
	window := cfg.IdleDeleteAfter
	if rec.Ephemeral {
		window = ephemeralIdleWindow(cfg)
	}
	return window > 0 && now > rec.LastActiveAt+idleSeconds(window)+idleSeconds(activityLag(cfg))
}

// reasonNoCapacity marks a 503 for which nothing was created, so the client can
// repeat the create even without a caller-supplied id.
const reasonNoCapacity = "no_capacity"

// capacityRetryAfter is the Retry-After sent with a reasonNoCapacity 503.
const capacityRetryAfter = "1"

var (
	// errRunnerAtCapacity is returned when the runner refused a create for
	// want of capacity.
	errRunnerAtCapacity = errors.New("sandbox runners are at capacity")
	// errRunnerNotReady is returned when the runner cannot start sandboxes.
	errRunnerNotReady = errors.New("no sandbox runners are registered or available")
)

// writeNoCapacity answers a create that the runner refused before it created
// anything.
func writeNoCapacity(w http.ResponseWriter, err error) {
	w.Header().Set("Retry-After", capacityRetryAfter)
	writeErrorReason(w, http.StatusServiceUnavailable, err.Error(), reasonNoCapacity)
}

// createOnRunner creates the sandbox on the runner. It returns
// errRunnerAtCapacity or errRunnerNotReady when the runner refused and created
// nothing. After any other error the runner can have created the sandbox.
// logAttrs are added to the log event of a failure.
func createOnRunner(ctx context.Context, control SandboxControl, sandboxID string, options *runnerruntime.CreateOptions, logAttrs ...any) error {
	// Not the context of the client: a disconnect must not cancel a create the
	// runner finishes anyway (see runnerCreateBudget).
	createCtx, cancelCreate := context.WithTimeout(context.WithoutCancel(ctx), runnerCreateBudget)
	defer cancelCreate()
	err := control.CreateSandbox(createCtx, sandboxID, options)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, runnerruntime.ErrCapacityExhausted):
		slog.WarnContext(ctx, "create sandbox failed: runner refused for capacity", append([]any{"sandbox_id", sandboxID, "error", err}, logAttrs...)...)
		return errRunnerAtCapacity
	case errors.Is(err, runnerruntime.ErrRuntimeNotReady):
		slog.WarnContext(ctx, "create sandbox failed: runner not ready", append([]any{"sandbox_id", sandboxID, "error", err}, logAttrs...)...)
		return errRunnerNotReady
	}
	slog.ErrorContext(ctx, "create sandbox failed: runner create", append([]any{"sandbox_id", sandboxID, "error", err}, logAttrs...)...)
	return fmt.Errorf("failed to create container: %w", err)
}

// runnerCreateBudget is the deadline for the runner create, used instead of
// the client's request context: a client disconnect must not cancel the
// create, because the runner would finish it anyway and the resulting sandbox,
// with no store row, would hold a slot that quota and the idle sweeper cannot
// see. The runtime's own create budget plus a margin.
const runnerCreateBudget = runnerruntime.CreateBudget + time.Minute

func handleCreateSandbox(s generalSandboxStore, tenants tenantGetter, control SandboxControl, cfg *config.APIConfig, rec *metrics.APIRecorder, quota *tenantQuota) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		success := false
		defer func() { rec.ObserveSandboxOp(metrics.OpCreate, success) }()

		authID, ok := authFromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		// Before any work: the tenant resolution below defaults to the admin
		// pseudo-tenant, which must never apply to a role other than admin.
		if authID.Role != roleAdmin && authID.Role != roleTenant {
			writeError(w, http.StatusForbidden, "sandbox access requires an admin or tenant API key")
			return
		}

		var req createSandboxRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCreateBodyBytes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		leftOutVolumes, volumesAccepted := leaveOutVolumes(req.Volumes)
		if !volumesAccepted {
			writeError(w, http.StatusBadRequest, "volumes are not supported: mark the volume optional, or use the shared directory /shared")
			return
		}
		egressField := ""
		if req.Egress != nil {
			egressField = *req.Egress
		}
		egress, err := runnerruntime.ParseEgress(egressField)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		sandboxID := generateUUID()
		if req.ID != nil {
			if !isValidUUID(*req.ID) {
				writeError(w, http.StatusBadRequest, "invalid sandbox id")
				return
			}
			sandboxID = *req.ID

			unlock, err := s.LockSandbox(r.Context(), sandboxID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			defer unlock()

			// Any kind: the id of a sandbox of another kind is not free.
			existing, err := s.GetAnyKind(sandboxID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if existing != nil {
				if existing.Kind != store.KindGeneral || !canAccessSandbox(r, existing) {
					writeError(w, http.StatusConflict, "sandbox id unavailable")
					return
				}
				if !isPastIdleDeleteWindow(existing, cfg, time.Now().Unix()) {
					success = writeExistingSandbox(w, existing, egress, req.Egress != nil)
					return
				}
				if !deleteSandboxRecord(w, r, s, control, existing) {
					return
				}
			}
		}

		tenantID := store.AdminTenantID
		releaseQuota := func(bool) {}
		if authID.Role == roleTenant {
			tenantID = authID.TenantID
			tenant, err := tenants.GetTenant(tenantID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if tenant == nil {
				writeError(w, http.StatusUnauthorized, "invalid API key")
				return
			}
			var ok bool
			releaseQuota, ok, err = quota.reserve(tenantID, tenant.MaxSandboxes)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if !ok {
				writeError(w, http.StatusForbidden, "tenant sandbox quota exceeded")
				return
			}
		}
		// A create that is not saved frees its slot on return, after any
		// runner rollback; a saved one right after the save, below.
		defer releaseQuota(false)

		obs.FieldsFrom(r.Context()).Add("sandbox_id", sandboxID)
		now := time.Now().Unix()
		err = createOnRunner(r.Context(), control, sandboxID, &runnerruntime.CreateOptions{Egress: egress},
			"tenant_id", tenantID, "ephemeral", req.Ephemeral, "egress", egress)
		if errors.Is(err, errRunnerAtCapacity) || errors.Is(err, errRunnerNotReady) {
			writeNoCapacity(w, err)
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Undoes the runner create when the sandbox cannot be tracked as asked.
		// Fresh deadline: the create may have used up most of its own.
		rollbackRunnerCreate := func() {
			deleteCtx, cancelDelete := context.WithTimeout(context.WithoutCancel(r.Context()), runnerCreateBudget)
			delErr := control.DeleteSandbox(deleteCtx, sandboxID)
			cancelDelete()
			if delErr != nil {
				slog.ErrorContext(
					r.Context(),
					"create sandbox failed: compensating runner delete, sandbox is untracked",
					"sandbox_id", sandboxID,
					"error", delErr,
				)
			}
		}

		record := &store.SandboxRecord{
			ID:           sandboxID,
			Status:       "running",
			CreatedAt:    now,
			LastActiveAt: now,
			DaemonPort:   8081,
			TenantID:     tenantID,
			Ephemeral:    req.Ephemeral,
			Egress:       string(egress),
			Kind:         store.KindGeneral,
		}
		if err := s.Create(record); err != nil {
			rollbackRunnerCreate()
			// Unless the store refused the row, it may have been saved anyway,
			// say when a commit's reply was lost: count it as saved, the safe side.
			releaseQuota(!errors.Is(err, store.ErrTenantQuotaExceeded) && !errors.Is(err, store.ErrTenantNotFound))
			if existing, getErr := s.GetAnyKind(sandboxID); getErr == nil && existing != nil {
				if existing.Kind != store.KindGeneral || !canAccessSandbox(r, existing) {
					writeError(w, http.StatusConflict, "sandbox id unavailable")
					return
				}
				success = writeExistingSandbox(w, existing, egress, req.Egress != nil)
				return
			}
			if errors.Is(err, store.ErrTenantQuotaExceeded) {
				// Passed the check above, but creates on other API pods
				// were saved first and filled the quota, or it was lowered.
				slog.WarnContext(
					r.Context(),
					"create sandbox refused: tenant quota filled by concurrent creates",
					"sandbox_id", sandboxID,
					"tenant_id", tenantID,
				)
				writeError(w, http.StatusForbidden, "tenant sandbox quota exceeded")
				return
			}
			slog.ErrorContext(
				r.Context(),
				"create sandbox failed: store record",
				"sandbox_id", sandboxID,
				"error", err,
			)
			if errors.Is(err, store.ErrTenantNotFound) {
				writeError(w, http.StatusConflict, "tenant not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to store sandbox: "+err.Error())
			return
		}
		releaseQuota(true)
		slog.InfoContext(
			r.Context(),
			"create sandbox succeeded",
			"sandbox_id", sandboxID,
		)

		response := sandboxResponse(record)
		response.Volumes = leftOutVolumes
		writeJSON(w, http.StatusCreated, response)
		success = true
	}
}

// writeExistingSandbox answers a create whose id the caller already owns with
// that sandbox. Egress is fixed at creation, so the egress the request names
// has to be that of the sandbox: a caller asking for none must not get an open
// sandbox back and take it for sealed. egress is the request's parsed mode;
// egressGiven is false when the request left it out, in which case whatever
// the sandbox has is fine.
func writeExistingSandbox(w http.ResponseWriter, existing *store.SandboxRecord, egress runnerruntime.Egress, egressGiven bool) bool {
	if egressGiven && string(egress) != existing.Egress {
		writeError(w, http.StatusConflict, "sandbox exists with egress "+existing.Egress)
		return false
	}
	writeJSON(w, http.StatusOK, sandboxResponse(existing))
	return true
}

func deleteSandboxRecord(w http.ResponseWriter, r *http.Request, s generalSandboxStore, control SandboxControl, rec *store.SandboxRecord) bool {
	if err := control.DeleteSandbox(r.Context(), rec.ID); err != nil {
		writeError(w, http.StatusBadGateway, "failed to delete container: "+err.Error())
		return false
	}
	if err := s.Delete(rec.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	return true
}

func handleDeleteSandbox(s generalSandboxStore, control SandboxControl, mrec *metrics.APIRecorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpDelete, success) }()

		id := r.PathValue("id")
		if !isValidUUID(id) {
			writeError(w, http.StatusBadRequest, "invalid sandbox id")
			return
		}

		unlock, err := s.LockSandbox(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer unlock()

		rec, err := s.GetGeneralSandbox(id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if rec == nil || !canAccessSandbox(r, rec) {
			// Same 404 as GET for missing and inaccessible — do not leak
			// cross-tenant existence via 204 vs 404.
			writeError(w, http.StatusNotFound, "sandbox not found")
			return
		}

		if !deleteSandboxRecord(w, r, s, control, rec) {
			return
		}

		w.WriteHeader(http.StatusNoContent)
		success = true
	}
}

var uuidRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func generateUUID() string {
	return uuid.New().String()
}

func isValidUUID(id string) bool {
	return id != "" && uuidRegex.MatchString(id)
}

// errRunnerRedirect marks a 3xx from the runner, which the proxy refuses: no
// runner route redirects, and relaying one would send a client, and the API key
// it holds, wherever the response points.
var errRunnerRedirect = errors.New("runner returned a redirect")

func newRunnerReverseProxy(transport http.RoundTripper, onResponse func(*http.Response)) *httputil.ReverseProxy {
	target := *runnerBaseURL
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&target)
			pr.Out.URL.Path = pr.In.URL.Path
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = target.Host
			// The runner needs no key, and the key of the client stays here.
			pr.Out.Header.Del("X-Api-Key")
			// Forward the trace context we established, never the caller's raw
			// header, which LoggingMiddleware has already validated or replaced.
			if tp := obs.Traceparent(pr.In.Context()); tp != "" {
				pr.Out.Header.Set(obs.HeaderTraceparent, tp)
			} else {
				pr.Out.Header.Del(obs.HeaderTraceparent)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// Before onResponse, so a redirect never counts as sandbox activity.
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				loc := resp.Header.Get("Location")
				if len(loc) > 200 {
					loc = loc[:200]
				}
				obs.FieldsFrom(resp.Request.Context()).Add("runner_redirect_status", resp.StatusCode, "runner_redirect_location", loc)
				return errRunnerRedirect
			}
			if onResponse != nil {
				onResponse(resp)
			}
			return nil
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, errRunnerRedirect) {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
			if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
				writeError(w, http.StatusBadRequest, "failed to read request body: "+maxBytesErr.Error())
				return
			}
			if strings.Contains(err.Error(), "request body too large") {
				writeError(w, http.StatusBadRequest, "failed to read request body: http: request body too large")
				return
			}
			writeError(w, http.StatusServiceUnavailable, "runner unavailable")
		},
	}
}

// reapSandboxIfRunnerGone deletes the store record when the runner's response
// says it no longer knows the sandbox.
//
// It returns the runner's verdict, not the outcome of the delete: true means
// "the runner says this sandbox is gone", so a failed delete still returns
// true. Callers use that to skip trackSandboxActivity, because a gone response is
// never evidence of a working sandbox — counting it as activity would let a
// retrying client refresh last_active_at and keep the idle sweeper from ever
// reclaiming the row left behind.
func reapSandboxIfRunnerGone(s sandboxDeleter, sandboxID string, resp *http.Response) bool {
	if !sandboxproxy.RunnerReportsSandboxGone(resp) {
		return false
	}
	if err := s.Delete(sandboxID); err != nil {
		slog.Error("remove sandbox after runner not-found", "sandbox_id", sandboxID, "err", err)
		return true
	}
	slog.Info("removed sandbox record after runner not-found", "sandbox_id", sandboxID)
	return true
}

// trackSandboxActivity counts a response as sandbox activity until its body is
// closed. Server errors deliberately do not count. The idle sweeper only stops
// a sandbox once last_active_at has gone stale, and only deletes one it has
// already stopped, so a client retrying a broken sandbox must not be able to
// refresh last_active_at or flip the status back to running — either would
// keep the sweeper from ever reclaiming it.
func trackSandboxActivity(activity *ActivityRecorder, rec *store.SandboxRecord, resp *http.Response) {
	if resp.StatusCode >= http.StatusInternalServerError {
		return
	}
	end := activity.trackResponse(rec)
	// The upgrade path needs the body unwrapped. No runner route upgrades.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		end()
		return
	}
	resp.Body = activityBody{ReadCloser: resp.Body, end: end}
}
