package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/mixaill76/n8n-sandlock-service/internal/api/config"
	"github.com/mixaill76/n8n-sandlock-service/internal/api/store"
	"github.com/mixaill76/n8n-sandlock-service/internal/codetask"
	"github.com/mixaill76/n8n-sandlock-service/internal/metrics"
	"github.com/mixaill76/n8n-sandlock-service/internal/obs"
	runnerruntime "github.com/mixaill76/n8n-sandlock-service/internal/runner/runtime"
)

// codeSandboxStore is the store of the code sandbox routes.
type codeSandboxStore interface {
	Create(record *store.SandboxRecord) error
	GetCodeSandbox(id string) (*store.SandboxRecord, error)
	GetCodeSandboxByName(tenantID, name string) (*store.SandboxRecord, error)
	ListCodeSandboxesByName(tenantID, name string) ([]*store.SandboxRecord, error)
	Delete(id string) error
	LockSandbox(ctx context.Context, id string) (unlock func(), err error)
}

// reasonSettingsMismatch marks a 409 for a create whose name already points to
// a code sandbox created with other settings.
const reasonSettingsMismatch = "sandbox_settings_mismatch"

// Code sandbox runtimes.
const (
	codeRuntimeJS     = "n8n-js"
	codeRuntimePython = "n8n-python"
)

// maxCodeCreateBody bounds the create request body.
const maxCodeCreateBody = 4096

var (
	codeNameRegex           = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	codeRuntimeVersionRegex = regexp.MustCompile(`^[A-Za-z0-9.+-]{1,64}$`)
)

type createCodeSandboxRequest struct {
	Name           string `json:"name"`
	Runtime        string `json:"runtime"`
	RuntimeVersion string `json:"runtimeVersion"`
	MaxConcurrency int    `json:"maxConcurrency"`
	MemoryMb       int    `json:"memoryMb"`
	IdleTimeoutMs  int64  `json:"idleTimeoutMs"`
	MaxAgeMs       int64  `json:"maxAgeMs"`
}

// isValidCodeName reports whether name can name a code sandbox. A name of only
// dots is refused: in a URL path, "." and ".." do not reach the name routes.
func isValidCodeName(name string) bool {
	return codeNameRegex.MatchString(name) && strings.Trim(name, ".") != ""
}

func (req *createCodeSandboxRequest) validate() error {
	switch {
	case !isValidCodeName(req.Name):
		return errors.New("invalid name: 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', ':' and '-', not only dots")
	case req.Runtime != codeRuntimeJS && req.Runtime != codeRuntimePython:
		return fmt.Errorf("invalid runtime: must be %q or %q", codeRuntimeJS, codeRuntimePython)
	case !codeRuntimeVersionRegex.MatchString(req.RuntimeVersion):
		return errors.New("invalid runtimeVersion")
	case req.MaxConcurrency <= 0:
		return errors.New("invalid maxConcurrency: must be greater than 0")
	case req.MemoryMb < codetask.MinSandboxMemoryMB:
		return fmt.Errorf("invalid memoryMb: must be at least %d", codetask.MinSandboxMemoryMB)
	case req.IdleTimeoutMs < 0:
		return errors.New("invalid idleTimeoutMs: must not be negative")
	case req.MaxAgeMs < 0:
		return errors.New("invalid maxAgeMs: must not be negative")
	}
	return nil
}

// checkMaximums refuses a limit of req above the largest one cfg allows for a
// new sandbox.
func (req *createCodeSandboxRequest) checkMaximums(cfg *config.APIConfig) error {
	switch {
	case req.MaxConcurrency > cfg.CodeMaxConcurrency:
		return fmt.Errorf("invalid maxConcurrency: must be at most %d", cfg.CodeMaxConcurrency)
	case req.MemoryMb > cfg.CodeMaxMemoryMB:
		return fmt.Errorf("invalid memoryMb: must be at most %d", cfg.CodeMaxMemoryMB)
	case req.IdleTimeoutMs > cfg.CodeMaxIdleTimeout.Milliseconds():
		return fmt.Errorf("invalid idleTimeoutMs: must be at most %d", cfg.CodeMaxIdleTimeout.Milliseconds())
	}
	return nil
}

// codeSandboxSettings are the request fields a code sandbox is created with,
// all but the name. Creates of one name get the current sandbox only when
// these are equal.
type codeSandboxSettings struct {
	Runtime        string `json:"runtime"`
	RuntimeVersion string `json:"runtimeVersion"`
	MaxConcurrency int    `json:"maxConcurrency"`
	MemoryMb       int    `json:"memoryMb"`
	IdleTimeoutMs  int64  `json:"idleTimeoutMs"`
	MaxAgeMs       int64  `json:"maxAgeMs"`
}

// optionsHash is the hex SHA-256 of the JSON of req's codeSandboxSettings.
func (req *createCodeSandboxRequest) optionsHash() string {
	// Marshalling a struct of strings and ints cannot fail.
	b, _ := json.Marshal(codeSandboxSettings{
		Runtime:        req.Runtime,
		RuntimeVersion: req.RuntimeVersion,
		MaxConcurrency: req.MaxConcurrency,
		MemoryMb:       req.MemoryMb,
		IdleTimeoutMs:  req.IdleTimeoutMs,
		MaxAgeMs:       req.MaxAgeMs,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// codeSandboxLimits are the limits a code sandbox runs with. IdleTimeoutMs 0
// means no idle timeout.
type codeSandboxLimits struct {
	MaxConcurrency int   `json:"maxConcurrency"`
	MemoryMb       int   `json:"memoryMb"`
	IdleTimeoutMs  int64 `json:"idleTimeoutMs"`
}

// appliedLimits returns the limits a sandbox with req's settings runs with.
// The service does not apply idleTimeoutMs: the idle window is the one of cfg.
func (req *createCodeSandboxRequest) appliedLimits(cfg *config.APIConfig) codeSandboxLimits {
	return codeSandboxLimits{
		MaxConcurrency: req.MaxConcurrency,
		MemoryMb:       req.MemoryMb,
		IdleTimeoutMs:  ephemeralIdleWindow(cfg).Milliseconds(),
	}
}

type codeSandboxResponse struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Created bool              `json:"created"`
	State   string            `json:"state"`
	Limits  codeSandboxLimits `json:"limits"`
}

// codeCreateError is a create failure with the response it gets.
type codeCreateError struct {
	code       int
	msg        string
	reason     string
	retryAfter string
}

func (e *codeCreateError) Error() string { return e.msg }

func writeCodeCreateError(w http.ResponseWriter, err error) {
	var cerr *codeCreateError
	switch {
	case errors.As(err, &cerr):
		if cerr.retryAfter != "" {
			w.Header().Set("Retry-After", cerr.retryAfter)
		}
		writeErrorReason(w, cerr.code, cerr.msg, cerr.reason)
	case errors.Is(err, errRunnerAtCapacity), errors.Is(err, errRunnerNotReady):
		writeNoCapacity(w, err)
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// codeCreateResult is what the creates of one name share.
type codeCreateResult struct {
	rec     *store.SandboxRecord
	created bool
}

// codeCreateOutcome is how one create ended, with the hash of its settings.
type codeCreateOutcome struct {
	hash string
	res  *codeCreateResult
	err  error
}

// createInTurn runs create, which has the settings of hash, when no other
// create of key is in progress on this pod. Otherwise it returns the outcome
// of that one, except its failure when its settings are other ones: that
// failure can come from those settings, so createInTurn takes a new turn. ran
// tells whether the result is from this call's create. It fails when ctx ends
// between two turns.
func createInTurn(ctx context.Context, flight *singleflight.Group, key, hash string, create func() (*codeCreateResult, error)) (*codeCreateResult, bool, error) {
	for {
		ran := false
		// The error is in the outcome, so that a failure comes with its hash.
		v, _, _ := flight.Do(key, func() (any, error) {
			ran = true
			res, err := create()
			return &codeCreateOutcome{hash: hash, res: res, err: err}, nil
		})
		outcome := v.(*codeCreateOutcome)
		if outcome.err == nil || outcome.hash == hash {
			return outcome.res, ran, outcome.err
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
}

// handleCreateCodeSandbox handles POST /code/sandboxes: it returns the
// current code sandbox of the name, or creates one. Concurrent creates of a
// name on this pod run one at a time through flight; across pods the store's
// unique name index decides, and a create that loses deletes its runner
// sandbox and returns the one that was saved.
func handleCreateCodeSandbox(s codeSandboxStore, tenants tenantGetter, control SandboxControl, cfg *config.APIConfig, mrec *metrics.APIRecorder, quota *tenantQuota, flight *singleflight.Group) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		success := false
		defer func() { mrec.ObserveSandboxOp(metrics.OpCreate, success) }()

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

		var req createCodeSandboxRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCodeCreateBody))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if err := req.validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		// Admin keys share the admin pseudo-tenant, which has no quota.
		owner := codeSandboxOwner{tenantID: store.AdminTenantID}
		if authID.Role == roleTenant {
			tenant, err := tenants.GetTenant(authID.TenantID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if tenant == nil {
				writeError(w, http.StatusUnauthorized, "invalid API key")
				return
			}
			owner = codeSandboxOwner{tenantID: tenant.ID, maxSandboxes: tenant.MaxSandboxes}
		}
		tenantID := owner.tenantID

		hash := req.optionsHash()
		// The shared create goes on when this client leaves: the others
		// waiting for it must not fail with it, and a runner create in
		// progress finishes anyway (see runnerCreateBudget).
		shared := r.WithContext(context.WithoutCancel(r.Context()))
		res, ran, err := createInTurn(r.Context(), flight, tenantID+"\x00"+req.Name, hash, func() (*codeCreateResult, error) {
			return createCodeSandbox(shared, s, control, cfg, quota, owner, &req, hash)
		})
		if err != nil {
			writeCodeCreateError(w, err)
			return
		}
		obs.FieldsFrom(r.Context()).Add("sandbox_id", res.rec.ID)
		if res.rec.OptionsHash != hash {
			writeErrorReason(w, http.StatusConflict, "sandbox name exists with other settings", reasonSettingsMismatch)
			return
		}
		code := http.StatusOK
		created := ran && res.created
		if created {
			code = http.StatusCreated
		}
		// The settings of the sandbox are those of req: their hashes are equal.
		writeJSON(w, code, &codeSandboxResponse{ID: res.rec.ID, Name: res.rec.Name, Created: created, State: "ready", Limits: req.appliedLimits(cfg)})
		success = true
	}
}

// codePlacementError gives a create error from createOnRunner its response.
// All errors but the runner refusals get a generic message: they can hold
// runner details. createOnRunner has logged them.
func codePlacementError(err error) error {
	if errors.Is(err, errRunnerAtCapacity) || errors.Is(err, errRunnerNotReady) {
		return err
	}
	switch {
	case errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported):
		return &codeCreateError{code: http.StatusBadGateway, msg: "runner does not support code sandboxes"}
	case errors.Is(err, runnerruntime.ErrInvalidCreateRequest):
		// The request is valid here, so the runner refused memoryMb.
		return &codeCreateError{code: http.StatusBadRequest, msg: "invalid memoryMb: outside the range the runner allows"}
	}
	return &codeCreateError{code: http.StatusInternalServerError, msg: "failed to create sandbox"}
}

// codeSandboxOwner is the tenant a code sandbox is created for.
type codeSandboxOwner struct {
	tenantID     string
	maxSandboxes int // 0 = unlimited
}

// createCodeSandbox returns the current code sandbox of the name, or creates
// it with req's settings.
func createCodeSandbox(r *http.Request, s codeSandboxStore, control SandboxControl, cfg *config.APIConfig, quota *tenantQuota, owner codeSandboxOwner, req *createCodeSandboxRequest, hash string) (*codeCreateResult, error) {
	ctx := r.Context()
	tenantID := owner.tenantID

	existing, err := s.GetCodeSandboxByName(tenantID, req.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil && !isPastIdleDeleteWindow(existing, cfg, time.Now().Unix()) {
		return &codeCreateResult{rec: existing}, nil
	}
	// After the return of the current sandbox: a maximum lowered since its
	// create must not refuse it.
	if err := req.checkMaximums(cfg); err != nil {
		return nil, &codeCreateError{code: http.StatusBadRequest, msg: err.Error()}
	}
	if existing != nil {
		// Past its idle window the sandbox is as good as gone, and its name
		// would keep pointing to it until the sweeper ran.
		if err := deleteIdleCodeSandbox(ctx, s, control, cfg, existing); err != nil {
			return nil, err
		}
	}

	releaseQuota, ok, err := quota.reserve(tenantID, owner.maxSandboxes)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &codeCreateError{code: http.StatusForbidden, msg: "tenant sandbox quota exceeded"}
	}
	// A create that is not saved frees its slot on return, after any runner
	// rollback; a saved one right after the save, below.
	defer releaseQuota(false)

	sandboxID := generateUUID()
	requested := &runnerruntime.CreateOptions{
		Egress: runnerruntime.EgressNone,
		CodeOpts: &runnerruntime.CodeOptions{
			Runtime: req.Runtime, MemoryMB: int64(req.MemoryMb), MaxConcurrency: req.MaxConcurrency,
		},
	}

	now := time.Now().Unix()
	if err := createOnRunner(ctx, control, sandboxID, requested, "tenant_id", tenantID, "kind", store.KindCode); err != nil {
		return nil, codePlacementError(err)
	}
	rollbackRunnerCreate := func() {
		deleteCtx, cancelDelete := context.WithTimeout(ctx, runnerCreateBudget)
		delErr := control.DeleteSandbox(deleteCtx, sandboxID)
		cancelDelete()
		if delErr != nil {
			slog.ErrorContext(ctx, "create code sandbox failed: compensating runner delete, sandbox is untracked",
				"sandbox_id", sandboxID, "error", delErr)
		}
	}

	record := &store.SandboxRecord{
		ID:            sandboxID,
		Status:        "running",
		CreatedAt:     now,
		LastActiveAt:  now,
		DaemonPort:    8081,
		TenantID:      tenantID,
		Ephemeral:     true,
		Egress:        string(runnerruntime.EgressNone),
		Kind:          store.KindCode,
		Name:          req.Name,
		OptionsHash:   hash,
		IdleTimeoutMs: req.IdleTimeoutMs,
		MaxAgeMs:      req.MaxAgeMs,
	}
	err = s.Create(record)
	if errors.Is(err, store.ErrSandboxNameTaken) {
		// Another API pod saved a sandbox for the name first.
		rollbackRunnerCreate()
		winner, getErr := s.GetCodeSandboxByName(tenantID, req.Name)
		if getErr != nil {
			return nil, getErr
		}
		if winner == nil {
			return nil, &codeCreateError{code: http.StatusServiceUnavailable, msg: "sandbox name changed during create, retry", retryAfter: "1"}
		}
		return &codeCreateResult{rec: winner}, nil
	}
	if errors.Is(err, store.ErrTenantQuotaExceeded) || errors.Is(err, store.ErrTenantNotFound) {
		rollbackRunnerCreate()
		slog.ErrorContext(ctx, "create code sandbox failed: store refused record",
			"sandbox_id", sandboxID, "error", err)
		if errors.Is(err, store.ErrTenantQuotaExceeded) {
			return nil, &codeCreateError{code: http.StatusForbidden, msg: "tenant sandbox quota exceeded"}
		}
		return nil, &codeCreateError{code: http.StatusConflict, msg: "tenant not found"}
	}
	if err != nil {
		// The row may have been saved anyway, say when a commit's reply was
		// lost. A saved row must keep its runner sandbox, or the name would
		// point to a sandbox that is gone.
		saved, getErr := s.GetCodeSandbox(sandboxID)
		if getErr == nil && saved != nil {
			releaseQuota(true)
			slog.WarnContext(ctx, "create code sandbox: record saved despite store error",
				"sandbox_id", sandboxID, "error", err)
			return &codeCreateResult{rec: saved, created: true}, nil
		}
		rollbackRunnerCreate()
		if getErr != nil {
			// Unknown whether the row is saved: remove it if it is, and count
			// it as saved for the quota, the safe side.
			if delErr := s.Delete(sandboxID); delErr != nil {
				slog.ErrorContext(ctx, "create code sandbox failed: removing a possibly saved record",
					"sandbox_id", sandboxID, "error", delErr)
			}
			releaseQuota(true)
		}
		slog.ErrorContext(ctx, "create code sandbox failed: store record",
			"sandbox_id", sandboxID, "error", err)
		return nil, &codeCreateError{code: http.StatusInternalServerError, msg: "failed to store sandbox: " + err.Error()}
	}
	releaseQuota(true)
	slog.InfoContext(ctx, "create code sandbox succeeded", "sandbox_id", sandboxID)
	return &codeCreateResult{rec: record, created: true}, nil
}

// deleteIdleCodeSandbox deletes found, a code sandbox past its idle window,
// unless it has been deleted or become active since.
func deleteIdleCodeSandbox(ctx context.Context, s codeSandboxStore, control SandboxControl, cfg *config.APIConfig, found *store.SandboxRecord) error {
	ctx, cancel := context.WithTimeout(ctx, runnerCreateBudget)
	defer cancel()
	_, err := deleteCodeSandbox(ctx, s, control, found.ID, func(rec *store.SandboxRecord) bool {
		return rec.TenantID == found.TenantID && rec.Name == found.Name &&
			isPastIdleDeleteWindow(rec, cfg, time.Now().Unix())
	})
	var runnerErr *codeRunnerDeleteError
	if errors.As(err, &runnerErr) {
		return &codeCreateError{code: http.StatusBadGateway, msg: "failed to delete idle sandbox: " + runnerErr.err.Error()}
	}
	return err
}
