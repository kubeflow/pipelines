// Copyright 2026 The Kubeflow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package mlflow provides a shared Go HTTP client for the MLflow REST API.
// It is used by the API server, driver, and launcher to create experiments,
// create/update/search runs, log-batch metrics/params, and set tags.
package mlflow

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
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/golang/glog"
	"github.com/google/uuid"
)

// Auth type constants.
const (
	// IdempotencyTagKey, when present in the tags passed to CreateRun, enables
	// idempotent create-with-retry: on a transient failure the client searches
	// the experiment for a run already carrying this tag before recreating.
	IdempotencyTagKey = "mlflow.kfp.idempotencyKey"

	// CreateRequestTagKey is added by CreateRun next to IdempotencyTagKey with a
	// value unique to the call. Recovery matches both tags, so a retry reuses
	// only a run created by the same call, never one created by a concurrent
	// request for the same KFP run ID.
	CreateRequestTagKey = "mlflow.kfp.createRequestId"

	// TaskLogicalKeyTagKey stores the canonical KFP logical task key (matching
	// TaskStore's idx_tasks_logical_key) so CreateRunWithTaskIdentity can
	// recover an existing nested run across sequential driver restarts without
	// reusing CreateRequestTagKey.
	TaskLogicalKeyTagKey = "mlflow.kfp.taskLogicalKey"

	// MaxIdempotentAttempts bounds the retries for any idempotent MLflow call
	// (reads, set/last-write-wins writes, and the dedup-protected creates). The
	// MLflow operation context budget is sized to this many per-call timeouts so
	// the attempts fit within it.
	MaxIdempotentAttempts = 3

	AuthTypeKubernetes = "kubernetes"
	AuthTypeBearer     = "bearer"
	AuthTypeBasicAuth  = "basic-auth"
	AuthTypeNone       = "none"
)

// Retry policy defaults.
const (
	DefaultRetryInitial time.Duration = 500 * time.Millisecond
	DefaultRetryMax     time.Duration = 10 * time.Second
	DefaultRetryElapsed time.Duration = 60 * time.Second
)

// idempotentRetryInitialBackoff is the base wait before the first retry.
// It is a var so tests can shorten it.
var idempotentRetryInitialBackoff = 500 * time.Millisecond

// MLflow REST API paths.
const (
	pathExperimentsCreate    = "/api/2.0/mlflow/experiments/create"
	pathExperimentsGet       = "/api/2.0/mlflow/experiments/get"
	pathExperimentsGetByName = "/api/2.0/mlflow/experiments/get-by-name"
	pathRunsCreate           = "/api/2.0/mlflow/runs/create"
	pathRunsGet              = "/api/2.0/mlflow/runs/get"
	pathRunsUpdate           = "/api/2.0/mlflow/runs/update"
	pathRunsSetTag           = "/api/2.0/mlflow/runs/set-tag"
	pathRunsSearch           = "/api/2.0/mlflow/runs/search"
	pathRunsLogBatch         = "/api/2.0/mlflow/runs/log-batch"
)

// Workspace header used when workspace-based multi-tenancy is enabled.
const workspaceHeader = "X-MLflow-Workspace"

// ParentRunTagKey is a key used to store parent run ID as a Tag.
const ParentRunTagKey = "mlflow.parentRunId"

// RetryPolicy configures the exponential backoff for retrying failed requests.
type RetryPolicy struct {
	InitialInterval time.Duration
	MaxInterval     time.Duration
	MaxElapsedTime  time.Duration
	Multiplier      float64
}

// Config holds the configuration for creating a new Client.
type Config struct {
	Endpoint          string
	HTTPClient        *http.Client
	BearerToken       string
	Username          string
	Password          string
	WorkspacesEnabled bool
	Workspace         string
	Retry             RetryPolicy
}

// Param represents a single parameter key-value pair from a run, used in request to POST /api/2.0/mlflow/runs/log-batch
type Param struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Metric represents a scalar metric recorded during a run, used in request to POST /api/2.0/mlflow/runs/log-batch
type Metric struct {
	Key       string  `json:"key"`
	Value     float64 `json:"value"`
	Timestamp int64   `json:"timestamp"`
	Step      int64   `json:"step"`
}

// Tag represents a key-value tag to set on an MLflow run.
type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// LogBatchRequest represents the request to POST /api/2.0/mlflow/runs/log-batch
type LogBatchRequest struct {
	RunID   string   `json:"run_id"`
	Params  []Param  `json:"params"`
	Metrics []Metric `json:"metrics"`
	Tags    []Tag    `json:"tags"`
}

// MLflowExperiment represents an MLflow experiment as returned by the REST API.
type MLflowExperiment struct {
	ID   string `json:"experiment_id"`
	Name string `json:"name"`
}

// MLflowRun is the part of an MLflow run, as returned by the REST API, that
// callers read.
type MLflowRun struct {
	Info struct {
		ExperimentID string `json:"experiment_id"`
		Status       string `json:"status"`
	} `json:"info"`
	Data struct {
		Tags []Tag `json:"tags"`
	} `json:"data"`
}

// SearchRunsResponse is the parsed response from POST /api/2.0/mlflow/runs/search.
type SearchRunsResponse struct {
	Runs          []json.RawMessage `json:"runs"`
	NextPageToken string            `json:"next_page_token"`
}

// Client is a shared HTTP client for interacting with the MLflow REST API.
type Client struct {
	endpoint          *url.URL
	httpClient        *http.Client
	bearerToken       string
	username          string
	password          string
	workspacesEnabled bool
	workspace         string
}

// IsSupportedAuthType reports whether authType is supported by the MLflow integration.
func IsSupportedAuthType(authType string) bool {
	switch authType {
	case AuthTypeKubernetes, AuthTypeBearer, AuthTypeBasicAuth, AuthTypeNone:
		return true
	default:
		return false
	}
}

// NewClient creates a new MLflow REST API client.
// The provided HTTPClient's transport is wrapped with a retryRoundTripper
// that retries transient (5xx / network) errors with exponential backoff.
func NewClient(cfg Config) (*Client, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("MLflow endpoint is required")
	}
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil {
		return nil, fmt.Errorf("invalid MLflow endpoint %q: %w", cfg.Endpoint, err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	// Wrap the transport with retry logic.
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	httpClient.Transport = &retryRoundTripper{
		next:  base,
		retry: cfg.Retry,
	}
	return &Client{
		endpoint:          u,
		httpClient:        httpClient,
		bearerToken:       cfg.BearerToken,
		username:          cfg.Username,
		password:          cfg.Password,
		workspacesEnabled: cfg.WorkspacesEnabled,
		workspace:         cfg.Workspace,
	}, nil
}

// GetExperiment looks up an MLflowExperiment by ID.
func (c *Client) GetExperiment(ctx context.Context, experimentID string) (*MLflowExperiment, error) {
	reqURL := c.buildURL(pathExperimentsGet)
	q := reqURL.Query()
	q.Set("experiment_id", experimentID)
	reqURL.RawQuery = q.Encode()

	respBody, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create GetExperiment request: %w", err)
		}
		c.applyHeaders(req)
		return c.do(req)
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Experiment MLflowExperiment `json:"experiment"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse GetExperiment response: %w", err)
	}
	return &result.Experiment, nil
}

// GetExperimentByName looks up an MLflowExperiment by name.
func (c *Client) GetExperimentByName(ctx context.Context, name string) (*MLflowExperiment, error) {
	reqURL := c.buildURL(pathExperimentsGetByName)
	q := reqURL.Query()
	q.Set("experiment_name", name)
	reqURL.RawQuery = q.Encode()

	respBody, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create GetExperimentByName request: %w", err)
		}
		c.applyHeaders(req)
		return c.do(req)
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Experiment MLflowExperiment `json:"experiment"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse GetExperimentByName response: %w", err)
	}
	return &result.Experiment, nil
}

// CreateExperiment creates a new MLflow experiment. Returns the experiment ID.
// CreateExperiment creates an experiment, recovering the existing id if a
// concurrent or previously-lost-response create already made it. Under load the
// single-worker MLflow server can leave a create request queued past the
// per-call timeout, so the create is retried on transient failures; the
// create-or-get recovery keeps those retries idempotent.
func (c *Client) CreateExperiment(ctx context.Context, name string, description *string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < MaxIdempotentAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		id, err := c.createExperimentOnce(ctx, name, description)
		if err == nil {
			return id, nil
		}
		// A prior attempt (whose response was lost) or a concurrent caller may
		// have already created it; recover the id by name.
		if IsAlreadyExistsError(err) {
			exp, getErr := c.GetExperimentByName(ctx, name)
			if getErr == nil {
				return exp.ID, nil
			}
			lastErr = getErr
		} else {
			if !isRetryableTransientError(err) {
				return "", err
			}
			lastErr = err
		}
		if attempt < MaxIdempotentAttempts-1 {
			if !sleepWithContext(ctx, idempotentRetryBackoff(attempt)) {
				return "", ctx.Err()
			}
		}
	}
	return "", fmt.Errorf("CreateExperiment %q failed after %d attempts: %w", name, MaxIdempotentAttempts, lastErr)
}

func (c *Client) createExperimentOnce(ctx context.Context, name string, description *string) (string, error) {
	body := map[string]interface{}{
		"name": name,
	}
	if description != nil {
		body["description"] = *description
	}
	respBody, err := c.postJSON(ctx, pathExperimentsCreate, body)
	if err != nil {
		return "", err
	}
	var result struct {
		ExperimentID string `json:"experiment_id"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", fmt.Errorf("failed to parse CreateExperiment response: %w", err)
	}
	return result.ExperimentID, nil
}

// CreateRun creates a new MLflow run under the given experiment. When the tags
// include IdempotencyTagKey, a transient create failure is retried safely: the
// client first searches the experiment for a run created by an earlier attempt
// of this call whose response was lost, and reuses it instead of creating a
// duplicate. Without the tag, the run is created exactly once, preserving prior
// behavior.
func (c *Client) CreateRun(ctx context.Context, experimentID, runName string, tags []Tag) (string, error) {
	idempotencyKey := tagValue(tags, IdempotencyTagKey)
	if idempotencyKey == "" {
		return c.createRunOnce(ctx, experimentID, runName, tags)
	}
	requestID := uuid.NewString()
	tags = append(append([]Tag(nil), tags...), Tag{Key: CreateRequestTagKey, Value: requestID})

	var lastErr error
	for attempt := 0; attempt < MaxIdempotentAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		runID, err := c.createRunOnce(ctx, experimentID, runName, tags)
		if err == nil {
			return runID, nil
		}
		if !isRetryableTransientError(err) {
			return "", err
		}
		lastErr = err
		// The failed attempt may have committed the run server-side before its
		// response was lost. Confirm via search before recreating; recreating
		// without a definitive answer risks a duplicate run.
		existing, confirmed, searchErr := c.findRunByIdempotencyTag(ctx, experimentID, idempotencyKey, requestID)
		if existing != "" {
			return existing, nil
		}
		if !confirmed {
			// The search could not determine whether the run exists, so we cannot
			// safely recreate it; fail rather than risk a duplicate.
			return "", fmt.Errorf("CreateRun in experiment %q failed and its idempotency search could not confirm the run's state (create error: %w; search error: %v)", experimentID, lastErr, searchErr)
		}
		// Confirmed absent: the create did not commit, so recreating is safe.
		if attempt < MaxIdempotentAttempts-1 {
			if !sleepWithContext(ctx, idempotentRetryBackoff(attempt)) {
				return "", ctx.Err()
			}
		}
	}
	return "", fmt.Errorf("CreateRun in experiment %q failed after %d attempts: %w", experimentID, MaxIdempotentAttempts, lastErr)
}

// CreateRunWithTaskIdentity creates or recovers a nested MLflow run identified
// by (experimentID, parentRunID, taskLogicalKey).
//
// Before issuing POST /runs/create, it performs a pre-create SearchRuns lookup
// scoped to experimentID, ParentRunTagKey, and TaskLogicalKeyTagKey:
//   - 0 matches: proceeds to create with a fresh CreateRequestTagKey per call.
//   - 1 match:   returns the existing run ID without modifying its status
//     (preserving RUNNING, FINISHED, FAILED, and KILLED runs as-is).
//   - >1 matches or inconclusive search: fails closed without creating a run.
//
// Limitations: MLflow tags are non-unique searchable metadata, so concurrent
// replays for the same task identity or MLflow search-indexing lag can still
// produce duplicate runs. This method does not provide distributed locking.
func (c *Client) CreateRunWithTaskIdentity(
	ctx context.Context,
	experimentID, runName, parentRunID, taskLogicalKey string,
	tags []Tag,
) (string, error) {
	if experimentID == "" || parentRunID == "" || taskLogicalKey == "" {
		return "", fmt.Errorf("experimentID, parentRunID, and taskLogicalKey are required")
	}

	existing, err := c.findRunByTaskIdentity(ctx, experimentID, parentRunID, taskLogicalKey)
	if err != nil {
		return "", err
	}
	if existing != "" {
		return existing, nil
	}

	requestID := uuid.NewString()
	callTags := make([]Tag, 0, len(tags)+4)
	for _, t := range tags {
		if t.Key == ParentRunTagKey || t.Key == TaskLogicalKeyTagKey || t.Key == IdempotencyTagKey || t.Key == CreateRequestTagKey {
			continue
		}
		callTags = append(callTags, t)
	}
	callTags = append(callTags,
		Tag{Key: ParentRunTagKey, Value: parentRunID},
		Tag{Key: TaskLogicalKeyTagKey, Value: taskLogicalKey},
		Tag{Key: IdempotencyTagKey, Value: taskLogicalKey},
		Tag{Key: CreateRequestTagKey, Value: requestID},
	)

	recoverRun := func(createErr error) (string, error) {
		recovered, searchErr := c.findRunByTaskIdentity(ctx, experimentID, parentRunID, taskLogicalKey)
		if searchErr != nil {
			if createErr == nil {
				return "", fmt.Errorf("CreateRunWithTaskIdentity in experiment %q received empty run_id and task identity lookup could not confirm the run's state: %w", experimentID, searchErr)
			}
			return "", fmt.Errorf("CreateRunWithTaskIdentity in experiment %q failed and task identity lookup could not confirm the run's state (create error: %w; search error: %w)", experimentID, createErr, searchErr)
		}
		return recovered, nil
	}

	var lastErr error
	for attempt := 0; attempt < MaxIdempotentAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		runID, err := c.createRunOnce(ctx, experimentID, runName, callTags)
		if err == nil {
			if runID != "" {
				return runID, nil
			}
			// A 2xx create response with an empty run.info.run_id (e.g. {} or null)
			// is an uncertain outcome: recover via a single identity lookup and
			// never issue another create.
			recovered, recErr := recoverRun(nil)
			if recErr != nil {
				return "", recErr
			}
			if recovered != "" {
				return recovered, nil
			}
			return "", fmt.Errorf("CreateRunWithTaskIdentity in experiment %q received empty run_id and task identity lookup found no matching run", experimentID)
		}
		if !isRetryableTransientError(err) {
			var readErr *responseBodyReadError
			var parseErr *createRunParseError
			if (errors.As(err, &readErr) && strings.HasSuffix(readErr.path, pathRunsCreate)) || errors.As(err, &parseErr) {
				recovered, recErr := recoverRun(err)
				if recErr != nil {
					return "", recErr
				}
				if recovered != "" {
					return recovered, nil
				}
			}
			return "", err
		}
		lastErr = err
		recovered, recErr := recoverRun(lastErr)
		if recErr != nil {
			return "", recErr
		}
		if recovered != "" {
			return recovered, nil
		}
		if attempt < MaxIdempotentAttempts-1 {
			if !sleepWithContext(ctx, idempotentRetryBackoff(attempt)) {
				return "", ctx.Err()
			}
		}
	}
	return "", fmt.Errorf("CreateRunWithTaskIdentity in experiment %q failed after %d attempts: %w", experimentID, MaxIdempotentAttempts, lastErr)
}

// findRunByTaskIdentity searches for runs in experimentID carrying both
// ParentRunTagKey and TaskLogicalKeyTagKey. It requests up to 2 results so it
// can distinguish 0 (absent), 1 (reusable), and >1 (ambiguous -> fail closed).
func (c *Client) findRunByTaskIdentity(ctx context.Context, experimentID, parentRunID, taskLogicalKey string) (string, error) {
	filter := fmt.Sprintf("tags.`%s` = '%s' AND tags.`%s` = '%s'",
		ParentRunTagKey, strings.ReplaceAll(parentRunID, "'", "''"),
		TaskLogicalKeyTagKey, strings.ReplaceAll(taskLogicalKey, "'", "''"))
	resp, searchErr := c.SearchRuns(ctx, []string{experimentID}, filter, 2, "")
	if searchErr != nil {
		return "", fmt.Errorf("task identity search failed in experiment %q: %w", experimentID, searchErr)
	}
	if resp.NextPageToken != "" {
		return "", fmt.Errorf("task identity search returned incomplete page (non-empty next_page_token) for parent %q and logical key %q in experiment %q; failing closed", parentRunID, taskLogicalKey, experimentID)
	}
	switch len(resp.Runs) {
	case 0:
		return "", nil
	case 1:
		var run struct {
			Info struct {
				RunID string `json:"run_id"`
			} `json:"info"`
		}
		if err := json.Unmarshal(resp.Runs[0], &run); err != nil {
			return "", fmt.Errorf("failed to parse searched run: %w", err)
		}
		if run.Info.RunID == "" {
			return "", fmt.Errorf("task identity search matched a run with empty run_id in experiment %q", experimentID)
		}
		return run.Info.RunID, nil
	default:
		return "", fmt.Errorf("task identity search matched %d runs for parent %q and logical key %q in experiment %q; failing closed", len(resp.Runs), parentRunID, taskLogicalKey, experimentID)
	}
}

func (c *Client) createRunOnce(ctx context.Context, experimentID, runName string, tags []Tag) (string, error) {
	body := map[string]interface{}{
		"experiment_id": experimentID,
		"run_name":      runName,
		"start_time":    time.Now().UnixMilli(),
	}
	if len(tags) > 0 {
		tagList := make([]map[string]string, len(tags))
		for i, t := range tags {
			tagList[i] = map[string]string{"key": t.Key, "value": t.Value}
		}
		body["tags"] = tagList
	}
	respBody, err := c.postJSON(ctx, pathRunsCreate, body)
	if err != nil {
		return "", err
	}
	var result struct {
		Run struct {
			Info struct {
				RunID string `json:"run_id"`
			} `json:"info"`
		} `json:"run"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return "", &createRunParseError{err: err}
	}
	return result.Run.Info.RunID, nil
}

// findRunByIdempotencyTag searches for a run in the experiment carrying the
// given IdempotencyTagKey and CreateRequestTagKey values, retrying the
// (read-only, safe) search on transient failures. It returns (runID, confirmed,
// err): confirmed is true only when the search completed and definitively
// answered whether the run exists (runID is set when found, "" when absent).
// When confirmed is false the caller must not recreate the run, since a
// duplicate cannot be ruled out.
func (c *Client) findRunByIdempotencyTag(ctx context.Context, experimentID, idempotencyKey, requestID string) (runID string, confirmed bool, err error) {
	// Escape single quotes so a tag value can never alter the filter grammar.
	filter := fmt.Sprintf("tags.`%s` = '%s' AND tags.`%s` = '%s'",
		IdempotencyTagKey, strings.ReplaceAll(idempotencyKey, "'", "''"),
		CreateRequestTagKey, strings.ReplaceAll(requestID, "'", "''"))
	// SearchRuns retries transient failures itself, so a returned error here is
	// definitive: the search could not confirm the run's state.
	resp, searchErr := c.SearchRuns(ctx, []string{experimentID}, filter, 1, "")
	if searchErr != nil {
		return "", false, searchErr
	}
	if len(resp.Runs) == 0 {
		return "", true, nil // confirmed absent
	}
	var run struct {
		Info struct {
			RunID string `json:"run_id"`
		} `json:"info"`
	}
	if unmarshalErr := json.Unmarshal(resp.Runs[0], &run); unmarshalErr != nil {
		return "", false, fmt.Errorf("failed to parse searched run: %w", unmarshalErr)
	}
	return run.Info.RunID, true, nil // confirmed present
}

// callWithIdempotentRetry runs an idempotent MLflow HTTP call, retrying it on
// transient failures (client timeout, network error, MLflow 5xx). Each attempt
// is a fresh request/response, so several fit within the operation context
// budget even though the per-call HTTP timeout bounds any single attempt. Only
// use this for idempotent calls (reads and set/last-write-wins writes); the
// non-idempotent creates are retried separately with duplicate protection, and
// log-batch is not retried because MLflow params are immutable.
func (c *Client) callWithIdempotentRetry(ctx context.Context, call func() ([]byte, error)) ([]byte, error) {
	var lastErr, answer error
	for attempt := 0; attempt < MaxIdempotentAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, endedBy(err, answer)
		}
		body, err := call()
		if err == nil {
			return body, nil
		}
		if !isRetryableTransientError(err) {
			return nil, err
		}
		lastErr = err
		answer = lastAnswerOf(err, answer)
		if attempt < MaxIdempotentAttempts-1 {
			if !sleepWithContext(ctx, idempotentRetryBackoff(attempt)) {
				return nil, endedBy(ctx.Err(), answer)
			}
		}
	}
	if answer != nil {
		return nil, answer
	}
	return nil, lastErr
}

// lastAnswerOf returns the answer to keep after an attempt failed with err. A
// timeout keeps it because the attempt never heard back. A connection failure
// drops it because the server is not answering now.
func lastAnswerOf(err, answer error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return err
	}
	var failed *connectionFailedError
	if errors.As(err, &failed) {
		return nil
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return answer
	}
	return nil
}

// endedBy returns the error for a call whose context is done. A deadline does
// not hide an answer the server already gave: callers decide on its status.
// Cancellation always wins.
func endedBy(ctxErr, answer error) error {
	if answer != nil && errors.Is(ctxErr, context.DeadlineExceeded) {
		return answer
	}
	return ctxErr
}

// isRetryableTransientError reports whether an error is transient and therefore
// worth retrying an idempotent request. Transient means: a context deadline /
// client per-call timeout, a network error that reports itself as a timeout, an
// MLflow API 5xx, or any other transport-level failure surfaced as a *url.Error
// (e.g. connection reset/refused). Definitive API errors (4xx) are not retried.
func isRetryableTransientError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 500
	}
	// Unclassified transport errors (connection reset/refused) are transient.
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// idempotentRetryBackoff returns the wait before the next retry attempt.
func idempotentRetryBackoff(attempt int) time.Duration {
	return idempotentRetryInitialBackoff * time.Duration(1<<attempt)
}

// sleepWithContext waits for d or until ctx is done, returning false if ctx
// ended first.
func sleepWithContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// tagValue returns the value of the first tag matching key, or "".
func tagValue(tags []Tag, key string) string {
	for _, t := range tags {
		if t.Key == key {
			return t.Value
		}
	}
	return ""
}

// GetRun returns the run with the given ID.
func (c *Client) GetRun(ctx context.Context, runID string) (*MLflowRun, error) {
	reqURL := c.buildURL(pathRunsGet)
	q := reqURL.Query()
	q.Set("run_id", runID)
	reqURL.RawQuery = q.Encode()

	respBody, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create GetRun request: %w", err)
		}
		c.applyHeaders(req)
		return c.do(req)
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Run MLflowRun `json:"run"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse GetRun response: %w", err)
	}
	return &result.Run, nil
}

// UpdateRun updates the status of an MLflow run.
func (c *Client) UpdateRun(ctx context.Context, runID, status string, endTimeMs *int64) error {
	body := map[string]interface{}{
		"run_id": runID,
		"status": status,
	}
	if endTimeMs != nil {
		body["end_time"] = *endTimeMs
	}
	_, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		return c.postJSON(ctx, pathRunsUpdate, body)
	})
	return err
}

// SetTag sets a single tag on an MLflow run.
func (c *Client) SetTag(ctx context.Context, runID, key, value string) error {
	body := map[string]interface{}{
		"run_id": runID,
		"key":    key,
		"value":  value,
	}
	_, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		return c.postJSON(ctx, pathRunsSetTag, body)
	})
	return err
}

// SearchRuns searches for runs matching a filter expression.
func (c *Client) SearchRuns(ctx context.Context, experimentIDs []string, filter string, maxResults int, pageToken string) (*SearchRunsResponse, error) {
	body := map[string]interface{}{
		"experiment_ids": experimentIDs,
		"filter":         filter,
		"max_results":    maxResults,
	}
	if pageToken != "" {
		body["page_token"] = pageToken
	}
	respBody, err := c.callWithIdempotentRetry(ctx, func() ([]byte, error) {
		return c.postJSON(ctx, pathRunsSearch, body)
	})
	if err != nil {
		return nil, err
	}
	if bytes.Equal(bytes.TrimSpace(respBody), []byte("null")) {
		return nil, fmt.Errorf("failed to parse SearchRuns response: top-level JSON null")
	}
	var result SearchRunsResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("failed to parse SearchRuns response: %w", err)
	}
	return &result, nil
}

// LogBatch logs a batch of metrics, params, and tags to an MLflow run.
func (c *Client) LogBatch(ctx context.Context, request LogBatchRequest) error {
	_, err := c.postJSON(ctx, pathRunsLogBatch, request)
	if err != nil {
		return err
	}
	return nil
}

// responseBodyReadError records a failure while reading an HTTP response body
// after the request was sent, so CreateRunWithTaskIdentity can distinguish an
// uncertain POST /runs/create outcome without string matching.
type responseBodyReadError struct {
	path string
	err  error
}

func (e *responseBodyReadError) Error() string {
	return fmt.Sprintf("failed to read response body from %s: %v", e.path, e.err)
}

func (e *responseBodyReadError) Unwrap() error {
	return e.err
}

// createRunParseError records a failure to parse a 2xx POST /runs/create
// response body so CreateRunWithTaskIdentity can treat it as an uncertain
// outcome and recover by identity without issuing another create.
type createRunParseError struct {
	err error
}

func (e *createRunParseError) Error() string {
	return fmt.Sprintf("failed to parse CreateRun response: %v", e.err)
}

func (e *createRunParseError) Unwrap() error {
	return e.err
}

// APIError represents an error response from the MLflow REST API.
type APIError struct {
	// StatusCode is the HTTP status. The body must not set it.
	StatusCode int    `json:"-"`
	ErrorCode  string `json:"error_code"`
	Message    string `json:"message"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("MLflow API error (HTTP %d, %s): %s", e.StatusCode, e.ErrorCode, e.Message)
}

// IsNotFoundError returns true if the error is an MLflow RESOURCE_DOES_NOT_EXIST error.
func IsNotFoundError(err error) bool {
	apiErr, ok := err.(*APIError)
	if !ok {
		return false
	}
	return apiErr.ErrorCode == "RESOURCE_DOES_NOT_EXIST" || apiErr.StatusCode == http.StatusNotFound
}

// IsAlreadyExistsError returns true if the error is an MLflow RESOURCE_ALREADY_EXISTS error.
func IsAlreadyExistsError(err error) bool {
	apiErr, ok := err.(*APIError)
	if !ok {
		return false
	}
	return apiErr.ErrorCode == "RESOURCE_ALREADY_EXISTS"
}

func (c *Client) buildURL(path string) *url.URL {
	u := *c.endpoint
	u.Path = strings.TrimRight(u.Path, "/") + path
	return &u
}

func (c *Client) applyHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")

	if c.username != "" && c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	} else if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}

	if c.workspacesEnabled && c.workspace != "" {
		req.Header.Set(workspaceHeader, c.workspace)
	}
}

func (c *Client) postJSON(ctx context.Context, path string, body interface{}) ([]byte, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body for %s: %w", path, err)
	}
	reqURL := c.buildURL(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request for %s: %w", path, err)
	}
	c.applyHeaders(req)
	return c.do(req)
}

func (c *Client) do(req *http.Request) ([]byte, error) {
	failed := new(atomic.Bool)
	req = req.WithContext(context.WithValue(req.Context(), connectionFailedKey{}, failed))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		err = fmt.Errorf("MLflow request %s %s failed: %w", req.Method, req.URL.Path, err)
		if failed.Load() {
			err = &connectionFailedError{err}
		}
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &responseBodyReadError{path: req.URL.Path, err: err}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, nil
	}

	apiErr := &APIError{StatusCode: resp.StatusCode}
	_ = json.Unmarshal(body, apiErr)
	return nil, apiErr
}

// noRetryPaths lists MLflow API paths that are non-idempotent.  Retrying
// these after a timeout could create duplicate server-side state.
var noRetryPaths = []string{
	pathRunsCreate,
	pathExperimentsCreate,
	pathRunsLogBatch,
}

// retryRoundTripper wraps an http.RoundTripper with exponential backoff retry
// logic for transient (5xx and network) errors.  Non-idempotent endpoints
// listed in noRetryPaths are executed exactly once.
type retryRoundTripper struct {
	next  http.RoundTripper
	retry RetryPolicy
}

func (rt *retryRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// Skip retries for non-idempotent endpoints to avoid duplicates.
	for _, path := range noRetryPaths {
		if strings.HasSuffix(req.URL.Path, path) {
			return rt.next.RoundTrip(req)
		}
	}

	// Ensure the request body can be replayed across retries.
	if req.Body != nil && req.GetBody == nil {
		bodyBytes, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to buffer request body for retry: %w", err)
		}
		req.Body.Close()
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bodyBytes)), nil
		}
		req.Body, _ = req.GetBody()
	}

	var resp *http.Response
	// lastAnswer is the last 5xx the server gave. When retries end without a
	// better outcome it is what the caller sees, so the status is not lost.
	var lastAnswer *http.Response
	operation := func() error {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return backoff.Permanent(ctxErr)
		}
		// Reset the request body for each attempt.
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return backoff.Permanent(fmt.Errorf("failed to reset request body: %w", err))
			}
			req.Body = body
		}

		var err error
		resp, err = rt.next.RoundTrip(req)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return backoff.Permanent(err)
			}
			// http.Client.Timeout can cancel the attempt with a plain error
			// just before the context reports its deadline.
			if deadline, ok := req.Context().Deadline(); ok && !time.Now().Before(deadline) {
				return backoff.Permanent(err)
			}
			// http.Client replaces the error when its timer fires, so a flag on
			// the context tells the caller that a connection failure happened.
			if failed, ok := req.Context().Value(connectionFailedKey{}).(*atomic.Bool); ok {
				failed.Store(true)
			}
			lastAnswer = nil
			glog.Warningf("MLflow request %s %s failed (will retry): %v", req.Method, req.URL.Path, err)
			return err
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}

		// 4xx — client error, not retryable.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return backoff.Permanent(&roundTripError{statusCode: resp.StatusCode})
		}

		// Anything else is retried. Drain and close the body so the connection
		// can be reused on the next attempt. Only a 5xx is kept as the answer:
		// a kept redirect would be followed with the credentials, and a POST
		// would be replayed or turned into a GET.
		statusCode := resp.StatusCode
		glog.Warningf("MLflow request %s %s returned %d (will retry)", req.Method, req.URL.Path, statusCode)
		if statusCode >= http.StatusInternalServerError {
			lastAnswer = bufferAnswer(resp)
		} else {
			// The last attempt describes the server now, so an earlier 5xx goes.
			lastAnswer = nil
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		resp = nil
		return fmt.Errorf("server returned %d", statusCode)
	}

	b := backoff.NewExponentialBackOff()
	if rt.retry.InitialInterval > 0 {
		b.InitialInterval = rt.retry.InitialInterval
	}
	if rt.retry.MaxInterval > 0 {
		b.MaxInterval = rt.retry.MaxInterval
	}
	if rt.retry.MaxElapsedTime > 0 {
		b.MaxElapsedTime = rt.retry.MaxElapsedTime
	}
	if rt.retry.Multiplier > 0 {
		b.Multiplier = rt.retry.Multiplier
	}

	retryBackoff := backoff.WithContext(b, req.Context())
	if err := backoff.Retry(operation, retryBackoff); err != nil {
		// If we have a response (4xx case), return it so the caller can parse the error body.
		if resp != nil {
			return resp, nil
		}
		// Retries that run out or hit a deadline after a 5xx end with that
		// answer. Cancellation still ends the call with its own error.
		if ctxErr := req.Context().Err(); errors.Is(ctxErr, context.Canceled) {
			return nil, ctxErr
		}
		if lastAnswer != nil {
			return lastAnswer, nil
		}
		return nil, err
	}
	return resp, nil
}

// maxBufferedAnswerBytes bounds the body kept from a 5xx answer.
const maxBufferedAnswerBytes = 64 << 10

// bufferAnswer reads the body of resp, closes it so the connection can be
// reused, and returns a copy that can be handed to the caller later.
func bufferAnswer(resp *http.Response) *http.Response {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedAnswerBytes))
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	answer := *resp
	answer.Body = io.NopCloser(bytes.NewReader(body))
	answer.ContentLength = int64(len(body))
	return &answer
}

// connectionFailedKey carries the flag that retryRoundTripper sets when a
// request fails on the connection and is retried.
type connectionFailedKey struct{}

// connectionFailedError marks an attempt in which the transport saw a
// connection failure, even when a timeout ended the attempt afterwards.
type connectionFailedError struct{ error }

func (e *connectionFailedError) Unwrap() error { return e.error }

// roundTripError is a sentinel used by retryRoundTripper to signal a permanent
// (non-retryable) HTTP status to the backoff loop while preserving the response.
type roundTripError struct {
	statusCode int
}

func (e *roundTripError) Error() string {
	return fmt.Sprintf("non-retryable HTTP %d", e.statusCode)
}
