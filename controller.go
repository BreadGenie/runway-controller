package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
	"github.com/hashicorp/go-retryablehttp"
)

func runController(path string) error {
	cfg, err := loadControllerConfig(path)
	if err != nil {
		return err
	}
	if cfg.OwnerID == "" {
		cfg.OwnerID = uuid.NewString()
	}
	if strings.EqualFold(strings.SplitN(cfg.CentralURL, ":", 2)[0], "http") {
		// Any local account that binds the port first receives the credential.
		fmt.Fprintln(os.Stderr, "warning: central_url is plaintext loopback HTTP; use it only on a single-user host while the tunnel is up")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	central, err := newCentralRPC(cfg)
	if err != nil {
		return err
	}
	claimStarted := time.Now()
	snapshot, err := central.Claim(ctx)
	if err != nil {
		return err
	}
	if snapshot.Fence <= 0 || snapshot.Pool.MaxConcurrency != 1 || !repositoryURL.MatchString(snapshot.Pool.RepositoryURL) || snapshot.Pool.ScaleSetID <= 0 {
		return errors.New("pilot requires a fenced pool, repository URL, existing scale set, and max_concurrency=1")
	}
	metrics := newControllerMetrics(snapshot, time.Now)
	metrics.renewed = claimStarted
	closeMetrics, err := startMetrics(cfg.MetricsListen, metrics.write)
	if err != nil {
		return err
	}
	defer closeMetrics()
	// Mutating GitHub calls must not be blindly retried by the SDK's HTTP
	// retry policy. Uncertain JIT outcomes are represented by Central phases.
	adminHTTP := retryablehttp.NewClient()
	adminHTTP.RetryMax = 0
	var rest *http.Client
	github, err := authenticatedControllerClient(ctx, snapshot.Pool.RepositoryURL, &rest, scaleset.WithRetryableHTTPClint(adminHTTP), scaleset.WithTimeout(20*time.Second))
	if err != nil {
		return err
	}
	engine := &pilotEngine{metrics: metrics, store: central, github: github, assignmentREST: rest, guest: commandTransport{observeCache: metrics.observeGuest, command: cfg.TransportCommand, timeout: time.Duration(cfg.TransportTimeoutSeconds) * time.Second}, snapshot: snapshot, now: time.Now}
	engine.logTrace = func(event controllerTrace) {
		writeControllerTrace(os.Stderr, cfg.Pool, event)
	}
	json.NewEncoder(os.Stderr).Encode(map[string]any{"event": "controller_claimed", "pool": cfg.Pool, "owner_id": cfg.OwnerID, "fence": snapshot.Fence})
	lifecycle := controllerLifecycle{
		engine: engine,
		open: func(ctx context.Context, pool pilotPool) (controllerSession, error) {
			return openGitHubSession(ctx, github, pool)
		},
		log: func(event string, err error) {
			fields := map[string]any{"event": event, "pool": cfg.Pool}
			if event == "controller_health" {
				fields["error"] = ""
				if err != nil {
					fields["error"] = redactHealthError(err.Error())
				}
			}
			json.NewEncoder(os.Stderr).Encode(fields)
		},
	}
	if err := lifecycle.Run(ctx); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "controller stopped; Central retains leases and enforces their deadlines")
	return nil
}
