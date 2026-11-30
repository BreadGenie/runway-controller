package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type controllerConfig struct {
	MetricsListen           string   `json:"metrics_listen,omitempty"`
	CentralURL              string   `json:"central_url"`
	CentralHost             string   `json:"central_host,omitempty"`
	CredentialFile          string   `json:"central_credential_file"`
	Pool                    string   `json:"pool"`
	OwnerID                 string   `json:"owner_id,omitempty"`
	TransportCommand        []string `json:"transport_command"`
	TransportTimeoutSeconds int      `json:"transport_timeout_seconds,omitempty"`
}

type pilotPool struct {
	RegionalCache  bool   `json:"regional_cache"`
	CacheService   string `json:"cache_service"`
	CacheCA        string `json:"cache_ca"`
	ID             string `json:"id"`
	Region         string `json:"region"`
	Team           string `json:"team"`
	RepositoryURL  string `json:"repository_url"`
	ScaleSetID     int    `json:"scale_set_id"`
	MaxConcurrency int    `json:"max_concurrency"`
	MaxJobSeconds  int    `json:"max_job_seconds"`
	Enabled        bool   `json:"enabled"`
}

type pilotLease struct {
	cachePool      pilotPool
	Ref            string    `json:"ref,omitempty"`
	SHA            string    `json:"sha,omitempty"`
	RepositoryID   int64     `json:"repository_id,omitempty"`
	DefaultBranch  string    `json:"default_branch,omitempty"`
	Verified       bool      `json:"verified,omitempty"`
	VerifyReason   string    `json:"verify_reason,omitempty"`
	RunAttempt     string    `json:"run_attempt,omitempty"`
	JobDisplayName string    `json:"job_display_name,omitempty"`
	JobWorkflowRef string    `json:"job_workflow_ref,omitempty"`
	EventName      string    `json:"event_name,omitempty"`
	Started        bool      `json:"started,omitempty"`
	ID             string    `json:"id"`
	Phase          string    `json:"phase"`
	RunnerName     string    `json:"runner_name"`
	RunnerID       int       `json:"runner_id"`
	JobID          string    `json:"job_id"`
	WorkflowRunID  string    `json:"workflow_run_id"`
	VMID           string    `json:"vm_id"`
	VMState        string    `json:"vm_state"`
	MeshAddress    string    `json:"mesh_address"`
	Deadline       time.Time `json:"deadline"`
	LastError      string    `json:"last_error"`
	JITState       string    `json:"jit_state"`
	RequestID      int64     `json:"request_id"`
	AcquireState   string    `json:"acquire_state"`
	Repository     string    `json:"repository"`
	RequestLabels  string    `json:"request_labels"`
}

type pilotSnapshot struct {
	Fence  int64        `json:"fence"`
	Pool   pilotPool    `json:"pool"`
	Leases []pilotLease `json:"leases"`
}

type leaseEvent struct {
	Ref            string `json:"ref,omitempty"`
	SHA            string `json:"sha,omitempty"`
	RepositoryID   int64  `json:"repository_id,omitempty"`
	DefaultBranch  string `json:"default_branch,omitempty"`
	Verified       bool   `json:"verified,omitempty"`
	VerifyReason   string `json:"verify_reason,omitempty"`
	RunAttempt     string `json:"run_attempt,omitempty"`
	JobDisplayName string `json:"job_display_name,omitempty"`
	JobWorkflowRef string `json:"job_workflow_ref,omitempty"`
	EventName      string `json:"event_name,omitempty"`
	Started        bool   `json:"started,omitempty"`
	RunnerID       int    `json:"runner_id,omitempty"`
	JobID          string `json:"job_id,omitempty"`
	WorkflowRunID  string `json:"workflow_run_id,omitempty"`
	RequestID      int64  `json:"request_id,omitempty"`
	Result         string `json:"result,omitempty"`
	Error          string `json:"error,omitempty"`
	Repository     string `json:"repository,omitempty"`
	// RequestLabels travels as one label per line, which is how the lease stores it. It is
	// a string rather than a slice so that encoding this struct carries the labels: a
	// `json:"-"` slice looked correct and meant any encoding of an event silently lost them.
	RequestLabels string `json:"request_labels,omitempty"`
}

// Central is the sole authority for ownership, capacity, lease state and VMs.
// Methods include the immutable fence acquired for this process instance.
type pilotStore interface {
	Renew(context.Context, string) (pilotSnapshot, error)
	Reserve(context.Context, string) (pilotLease, error)
	Update(context.Context, string, string, leaseEvent) (pilotLease, error)
	EnsureVM(context.Context, string) (pilotLease, error)
	DeleteVM(context.Context, string) (pilotLease, error)
}

type centralRPC struct {
	baseURL, host, authorization, pool, owner string
	fence                                     int64
	claimedPool                               pilotPool
	http                                      *http.Client
}

// Every call carries the pool's API credentials, so TLS is required unless
// the endpoint is an exact loopback host used by local testing and tunnels.
// Names and addresses that only resemble loopback are not loopback.
func validateCentralEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("central_url must be an endpoint without credentials, query or fragment")
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return errors.New("central_url must not target an unspecified address")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return errors.New("central_url requires HTTPS unless it is localhost, 127.0.0.1 or [::1]")
	default:
		return errors.New("central_url must be an HTTP(S) endpoint")
	}
}

func loadControllerConfig(path string) (controllerConfig, error) {
	var cfg controllerConfig
	data, err := readTrustedConfigFile(path, 1<<20)
	if errors.Is(err, errCacheInvalid) {
		return cfg, errors.New("controller configuration must be a regular file, not a symlink, owned by this user or root and not group or world writable")
	}
	if err != nil {
		return cfg, errors.New("cannot read controller configuration")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, errors.New("invalid controller configuration")
	}
	if err := validateCentralEndpoint(cfg.CentralURL); err != nil {
		return cfg, err
	}
	if cfg.Pool == "" || cfg.CredentialFile == "" || len(cfg.TransportCommand) == 0 || cfg.TransportCommand[0] == "" {
		return cfg, errors.New("controller requires pool, central_credential_file and transport_command")
	}
	if cfg.TransportTimeoutSeconds == 0 {
		cfg.TransportTimeoutSeconds = 90
	}
	if cfg.TransportTimeoutSeconds < 1 || cfg.TransportTimeoutSeconds > 600 {
		return cfg, errors.New("transport timeout must be between 1 and 600 seconds")
	}
	return cfg, nil
}

func newCentralRPC(cfg controllerConfig) (*centralRPC, error) {
	// Re-check here so no caller can attach the token to an endpoint the
	// configuration loader would have refused.
	if err := validateCentralEndpoint(cfg.CentralURL); err != nil {
		return nil, err
	}
	data, err := readOwnedPrivateFile(cfg.CredentialFile, 4096)
	if err != nil {
		return nil, errors.New("Central credential must be a private regular file owned by the controller's user, not a symlink or hard link")
	}
	credential := strings.TrimSpace(string(data))
	if !strings.Contains(credential, ":") || strings.ContainsAny(credential, "\r\n \t") {
		return nil, errors.New("Central credential file must contain api_key:api_secret")
	}
	return &centralRPC{baseURL: strings.TrimRight(cfg.CentralURL, "/"), host: cfg.CentralHost, authorization: "token " + credential, pool: cfg.Pool, owner: cfg.OwnerID, http: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// errCentralContended reports a Central refusal caused by a concurrent transaction holding a
// row lock past its wait timeout. Frappe surfaces this as HTTP 508, and its own message says
// to retry later, so callers treat it as a delay rather than a failure.
var errCentralContended = errors.New("Central returned HTTP 508; a concurrent transaction is blocking this one, retry later")

var errCentralFenceRejected = errors.New("Central denied fenced request (HTTP 403)")

func (c *centralRPC) call(ctx context.Context, method string, fields map[string]any, out any) error {
	payload := map[string]any{"pool": c.pool, "owner_id": c.owner}
	if method != "claim_pool" {
		payload["fence"] = c.fence
	}
	for k, v := range fields {
		payload[k] = v
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/method/runway.api."+method, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Central request")
	}
	req.Header.Set("Authorization", c.authorization)
	req.Header.Set("Content-Type", "application/json")
	if c.host != "" {
		req.Host = c.host
	}
	response, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Central %s transport failed; outcome may be uncertain", method)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		// 508 is Frappe's documented "a concurrent transaction is blocking this one, retry
		// later": a row lock was held past the lock wait timeout. The request was refused
		// before it changed anything, so the caller's durable lease is intact and retrying is
		// the entire recovery. It must not be reported as a rejection, because a rejected
		// mutation tears down the GitHub message session and unregisters the scale set.
		if response.StatusCode == http.StatusLoopDetected {
			return errCentralContended
		}
		if response.StatusCode == http.StatusForbidden && method != "claim_pool" {
			return fmt.Errorf("Central %s: %w", method, errCentralFenceRejected)
		}
		return fmt.Errorf("Central %s rejected (HTTP %d)", method, response.StatusCode)
	}
	var envelope struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&envelope); err != nil {
		return fmt.Errorf("Central %s returned invalid JSON", method)
	}
	if len(envelope.Message) == 0 || string(envelope.Message) == "null" {
		return fmt.Errorf("Central %s returned no record", method)
	}
	if err := json.Unmarshal(envelope.Message, out); err != nil {
		return fmt.Errorf("Central %s record does not match controller contract", method)
	}
	return nil
}

func (c *centralRPC) Claim(ctx context.Context) (pilotSnapshot, error) {
	var result pilotSnapshot
	err := c.call(ctx, "claim_pool", nil, &result)
	if err == nil {
		c.fence = result.Fence
		c.claimedPool = result.Pool
	}
	return result, err
}
func (c *centralRPC) Renew(ctx context.Context, lastError string) (pilotSnapshot, error) {
	var result pilotSnapshot
	err := c.call(ctx, "renew_pool", map[string]any{"last_error": lastError}, &result)
	if err == nil && (result.Fence != c.fence || result.Pool.ID != c.claimedPool.ID || result.Pool.RepositoryURL != c.claimedPool.RepositoryURL || result.Pool.ScaleSetID != c.claimedPool.ScaleSetID || result.Pool.MaxConcurrency != c.claimedPool.MaxConcurrency || result.Pool.Region != c.claimedPool.Region || result.Pool.Team != c.claimedPool.Team) {
		err = errors.New("Central pool identity changed; restart controller before further side effects")
	}
	return result, err
}
func (c *centralRPC) Reserve(ctx context.Context, id string) (pilotLease, error) {
	var result pilotLease
	err := c.call(ctx, "reserve_lease", map[string]any{"lease_id": id}, &result)
	return result, err
}
func (c *centralRPC) Update(ctx context.Context, id, event string, fields leaseEvent) (pilotLease, error) {
	var result pilotLease
	values := map[string]any{"ref": fields.Ref, "sha": fields.SHA, "repository_id": fields.RepositoryID, "default_branch": fields.DefaultBranch, "verified": fields.Verified, "verify_reason": fields.VerifyReason, "run_attempt": fields.RunAttempt, "job_display_name": fields.JobDisplayName, "job_workflow_ref": fields.JobWorkflowRef, "event_name": fields.EventName, "lease_id": id, "event": event, "runner_id": fields.RunnerID, "job_id": fields.JobID, "workflow_run_id": fields.WorkflowRunID, "request_id": fields.RequestID, "result": fields.Result, "error": fields.Error, "repository": fields.Repository, "request_labels": fields.RequestLabels}
	err := c.call(ctx, "update_lease", values, &result)
	return result, err
}
func (c *centralRPC) EnsureVM(ctx context.Context, id string) (pilotLease, error) {
	var result pilotLease
	err := c.call(ctx, "ensure_vm", map[string]any{"lease_id": id}, &result)
	return result, err
}
func (c *centralRPC) DeleteVM(ctx context.Context, id string) (pilotLease, error) {
	var result pilotLease
	err := c.call(ctx, "request_delete", map[string]any{"lease_id": id}, &result)
	return result, err
}
