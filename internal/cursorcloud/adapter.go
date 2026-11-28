// Package cursorcloud implements the H-CUR0 lifecycle through harness.
// It has only an injected fixture transport: no credentials, network client,
// workspace discovery, or server registration. Live policy is undecided.
package cursorcloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/google/uuid"
)

const (
	Name = "cursor-cloud"
	// SchemaSHA256 is the OpenAPI snapshot reviewed by H-CUR0, not a claim
	// that the current public beta API still matches it.
	SchemaSHA256     = "664e695207e9f72dd7dd296d60b576e68575f8e71ce18e6263a554850c072570"
	MaxRequestBytes  = 64 << 10
	MaxResponseBytes = 1 << 20
)

// Exchange receives only a method, a relative API path, and bounded JSON.
// A fixture supplies responses in memory; this package never opens a socket.
// Implementations must return when ctx ends. Response text is never logged.
type Exchange func(ctx context.Context, method, path string, body []byte) (Response, error)

type Response struct {
	Status int
	Body   []byte
}

// FixtureConfig freezes one synthetic approval scope. This is not a live
// workspace mapping or an unattended-cloud authorisation mechanism.
type FixtureConfig struct {
	ApprovedRequest harness.Request
	RepoURL         string
	StartingRef     string
	SchemaPin       string
	// Zero uses five seconds. Fixtures may accelerate polling; a future
	// live transport needs an account-wide rate limiter before wiring.
	PollInterval time.Duration
}

type FixtureAdapter struct {
	request      harness.Request
	requestHash  [32]byte
	repo, ref    string
	exchange     Exchange
	pollInterval time.Duration
	mu           sync.Mutex
	attempted    bool
}

var _ harness.Adapter = (*FixtureAdapter)(nil)

func NewFixtureAdapter(cfg FixtureConfig, exchange Exchange) (*FixtureAdapter, error) {
	if cfg.SchemaPin != SchemaSHA256 || exchange == nil {
		return nil, fmt.Errorf("%w: pinned schema and fixture exchange required", harness.ErrUnsupported)
	}
	if err := harness.Check(Name, supported(cfg.ApprovedRequest.Model), cfg.ApprovedRequest); err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.RepoURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Count(strings.Trim(u.Path, "/"), "/") != 1 || strings.TrimSpace(cfg.StartingRef) == "" {
		return nil, fmt.Errorf("%w: explicit fixture repository and ref required", harness.ErrInvalidRequest)
	}
	if cfg.PollInterval < 0 {
		return nil, harness.ErrInvalidRequest
	}
	interval := cfg.PollInterval
	if interval == 0 {
		interval = 5 * time.Second
	}
	req := cfg.ApprovedRequest
	binding := *req.Approval // Check requires unattended mode for this adapter.
	req.Approval = &binding
	return &FixtureAdapter{request: req, requestHash: requestHash(req), repo: cfg.RepoURL,
		ref: cfg.StartingRef, exchange: exchange, pollInterval: interval}, nil
}

func supported(model string) harness.Capabilities {
	// Follow-up request fixtures and native approvals are absent. No silent
	// resume, model alias, streaming, or required-cost fallback is offered.
	return harness.Capabilities{Launch: true, Cancel: true, Usage: true, Models: []string{model}}
}

func (a *FixtureAdapter) Name() string { return Name }

func (a *FixtureAdapter) Capabilities(ctx context.Context) (harness.Capabilities, error) {
	var models struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	r, err := a.call(ctx, "GET", "/v1/models", nil)
	if err != nil || r.Status != 200 || decode(r.Body, &models) != nil {
		return harness.Capabilities{}, fmt.Errorf("%w: model list unavailable", harness.ErrUnsupported)
	}
	for _, m := range models.Items {
		if m.ID == a.request.Model {
			return supported(m.ID), nil
		}
	}
	return harness.Capabilities{}, fmt.Errorf("%w: exact model absent", harness.ErrUnsupported)
}

func requestHash(req harness.Request) [32]byte {
	b, _ := json.Marshal(req)
	return sha256.Sum256(b)
}

func (a *FixtureAdapter) check(req harness.Request) error {
	if err := harness.Check(Name, supported(a.request.Model), req); err != nil {
		return err
	}
	if requestHash(req) != a.requestHash {
		return fmt.Errorf("%w: request differs from frozen fixture scope", harness.ErrInvalidRequest)
	}
	return nil
}

// AgentID uses only the attempt ID, never a display name or task name.
func AgentID(attemptID string) string {
	return "bc-" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("eyrie/cursor-cloud/attempt/"+attemptID)).String()
}

func (a *FixtureAdapter) Start(ctx context.Context, req harness.Request) (harness.Handle, error) {
	if err := a.check(req); err != nil {
		return nil, err
	}
	if _, err := a.Capabilities(ctx); err != nil {
		return nil, err
	}
	// Check the complete encoded payload, including JSON escaping and IDs.
	body, err := json.Marshal(struct {
		Prompt struct {
			Text string `json:"text"`
		} `json:"prompt"`
		Model struct {
			ID string `json:"id"`
		} `json:"model"`
		Name                string `json:"name"`
		AgentID             string `json:"agentId"`
		Repos               []repo `json:"repos"`
		WorkOnCurrentBranch bool   `json:"workOnCurrentBranch"`
		AutoCreatePR        bool   `json:"autoCreatePR"`
	}{Prompt: struct {
		Text string `json:"text"`
	}{req.Prompt},
		Model: struct {
			ID string `json:"id"`
		}{req.Model}, Name: "eyrie fixture",
		AgentID: AgentID(req.AttemptID), Repos: []repo{{URL: a.repo, StartingRef: a.ref}}})
	if err != nil || len(body) > MaxRequestBytes {
		return nil, fmt.Errorf("%w: encoded request exceeds limit", harness.ErrInvalidRequest)
	}
	// Eligibility and reservation share one lock. Cancellation observed
	// before registration cannot lose to launch. The transport also gets ctx.
	a.mu.Lock()
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if a.attempted {
		a.mu.Unlock()
		return nil, harness.ErrDuplicateAttempt
	}
	a.attempted = true
	a.mu.Unlock()
	r, err := a.call(ctx, "POST", "/v1/agents", body)
	if err == nil && (r.Status == 200 || r.Status == 201) {
		var created struct {
			Agent agent `json:"agent"`
			Run   run   `json:"run"`
		}
		if decode(r.Body, &created) == nil && a.validAgent(created.Agent, req) && validRun(created.Run, created.Agent.ID, created.Agent.LatestRunID) {
			return a.handle(created.Agent.ID, created.Run.ID), nil
		}
	}
	// Documented model rejection/rate limiting is known non-acceptance.
	// All transport failures, bad success output, server errors, and ID
	// conflicts need GET reconciliation. Even a 404 there permits no re-POST.
	var rejected struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err == nil && decode(r.Body, &rejected) == nil &&
		(r.Status == 400 && rejected.Error.Code == "invalid_model" || r.Status == 429 && rejected.Error.Code == "rate_limit_exceeded") {
		return nil, errors.New("Cursor rejected dispatch")
	}
	grace := req.Limits.CancelGrace
	if grace <= 0 {
		grace = harness.DefaultCancelGrace
	}
	reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	return a.Reconcile(reconcileCtx, req)
}

// Reconcile only GETs an attempt-derived agent. Callers use this after an
// ambiguous dispatch, including after restart; it never launches a new run.
func (a *FixtureAdapter) Reconcile(ctx context.Context, req harness.Request) (harness.Handle, error) {
	if err := a.check(req); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.attempted = true
	a.mu.Unlock()
	var observed agent
	r, err := a.call(ctx, "GET", "/v1/agents/"+AgentID(req.AttemptID), nil)
	if err == nil && r.Status == 200 && decode(r.Body, &observed) == nil && a.validAgent(observed, req) {
		return a.handle(observed.ID, observed.LatestRunID), nil
	}
	return nil, harness.ErrStartAmbiguous
}

type repo struct {
	URL         string `json:"url"`
	StartingRef string `json:"startingRef"`
}

type agent struct {
	ID                  string `json:"id"`
	LatestRunID         string `json:"latestRunId"`
	Repos               []repo `json:"repos"`
	WorkOnCurrentBranch *bool  `json:"workOnCurrentBranch"`
	AutoCreatePR        *bool  `json:"autoCreatePR"`
}

func (a *FixtureAdapter) validAgent(v agent, req harness.Request) bool {
	return v.ID == AgentID(req.AttemptID) && v.LatestRunID != "" && len(v.Repos) == 1 &&
		v.Repos[0] == (repo{a.repo, a.ref}) && v.WorkOnCurrentBranch != nil && !*v.WorkOnCurrentBranch &&
		v.AutoCreatePR != nil && !*v.AutoCreatePR
}

type Branch struct {
	RepoURL string `json:"repoUrl"`
	Branch  string `json:"branch"`
}

type run struct {
	ID      string `json:"id"`
	AgentID string `json:"agentId"`
	Status  string `json:"status"`
	Git     struct {
		Branches []Branch `json:"branches"`
	} `json:"git"`
}

func validRun(v run, agentID, runID string) bool {
	if runID == "" || v.ID != runID || v.AgentID != agentID {
		return false
	}
	switch v.Status {
	case "CREATING", "RUNNING", "FINISHED", "ERROR", "CANCELLED", "EXPIRED":
		return true
	}
	return false
}

var errResponseTooLarge = errors.New("Cursor response exceeds limit")

func decode(body []byte, dst any) error {
	if len(body) > MaxResponseBytes {
		return errResponseTooLarge
	}
	return json.Unmarshal(body, dst)
}

func (a *FixtureAdapter) call(ctx context.Context, method, path string, body []byte) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	r, err := a.exchange(ctx, method, path, bytes.Clone(body))
	if len(r.Body) > MaxResponseBytes {
		return Response{}, errResponseTooLarge
	}
	return r, err
}

func (a *FixtureAdapter) handle(agentID, runID string) *Handle {
	events := make(chan harness.Event)
	close(events) // No assistant/thinking stream or native prompts.
	return &Handle{adapter: a, agentID: agentID, runID: runID, events: events, cancelChanged: make(chan struct{})}
}

type Handle struct {
	adapter         *FixtureAdapter
	agentID, runID  string
	events          <-chan harness.Event
	mu              sync.Mutex
	terminal        *harness.Result
	branches        []Branch
	cancellation    *cancelAttempt
	cancelRequested bool
	cancelChanged   chan struct{}
	cancelCompleted uint64
	metadataCancel  context.CancelFunc
}

// Each overlapping caller observes the result of the same RPC. Failed RPCs
// release the reservation, while confirmed acceptance remains idempotent.
type cancelAttempt struct {
	done chan struct{}
	err  error
}

var _ harness.Handle = (*Handle)(nil)

func (h *Handle) NativeSession() string                         { return h.agentID }
func (h *Handle) Events() <-chan harness.Event                  { return h.events }
func (h *Handle) Respond(context.Context, string, string) error { return harness.ErrUnsupported }
func (h *Handle) path() string {
	return "/v1/agents/" + url.PathEscape(h.agentID) + "/runs/" + url.PathEscape(h.runID)
}

// Branches is observed remote output, not a merge receipt. The generic
// harness receipt has no branch field; no runtime result text is retained.
func (h *Handle) Branches() []Branch {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Branch(nil), h.branches...)
}

func (h *Handle) Cancel(ctx context.Context) error {
	h.mu.Lock()
	if h.metadataCancel != nil {
		h.metadataCancel()
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return err
	}
	if attempt := h.cancellation; attempt != nil {
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-attempt.done:
			return attempt.err
		}
	}
	attempt := &cancelAttempt{done: make(chan struct{})}
	h.cancellation = attempt
	h.cancelRequested = true
	// Notify observation before every RPC. Wait bounds retry wakes across
	// the entire cancellation phase, including successful nonterminal GETs.
	h.notifyCancelChanged()
	h.mu.Unlock()
	r, err := h.adapter.call(ctx, "POST", h.path()+"/cancel", nil)
	var id struct {
		ID string `json:"id"`
	}
	if err == nil && (r.Status != 200 || decode(r.Body, &id) != nil || id.ID != h.runID) {
		err = errors.New("Cursor cancellation unconfirmed")
	}
	h.mu.Lock()
	attempt.err = err
	if err != nil {
		h.cancellation = nil
	}
	close(attempt.done)
	h.cancelCompleted++
	// A start wake may have read RUNNING before this RPC landed. Its
	// completion permits a bounded extra observation even on failure. Both
	// status and retry delays share that budget; accepted retries wake once
	// more because acceptance is retained and cannot create further RPCs.
	h.notifyCancelChanged()
	h.mu.Unlock()
	// A 200 is only acceptance. Wait must still observe a terminal run.
	return err
}

// notifyCancelChanged requires h.mu. Each observation snapshots the current
// channel under the same lock, before GET, so RPC changes during either GET
// or its subsequent delay cannot be lost. Closed channels are never reused.
func (h *Handle) notifyCancelChanged() {
	close(h.cancelChanged)
	h.cancelChanged = make(chan struct{})
}

func (h *Handle) Wait(ctx context.Context) (harness.Result, error) {
	retryInterval := min(h.adapter.pollInterval, 25*time.Millisecond)
	cancelObserved := false
	completionWakeUsed := false
	for {
		h.mu.Lock()
		if h.terminal != nil {
			res := *h.terminal
			res.Usage = harness.NormalizeUsage(res.Usage)
			h.mu.Unlock()
			return res, nil
		}
		if h.cancelRequested && !cancelObserved {
			// Start a fresh retry budget for confirmation, independent of an
			// earlier outage. RPC completion and retries do not reset backoff.
			retryInterval = min(h.adapter.pollInterval, 25*time.Millisecond)
			cancelObserved = true
		}
		cancelChanged := h.cancelChanged
		cancelCompleted := h.cancelCompleted
		h.mu.Unlock()
		var observed run
		r, err := h.adapter.call(ctx, "GET", h.path(), nil)
		// A short first retry lets transient failures recover within cancel
		// grace. Consecutive failures back off to the configured poll interval
		// instead of sustaining that faster cadence on rate limits or outages.
		// Invalid output still reaches the harness's stop/reconcile path.
		if transientObservation(r, err) {
			if err := h.nextObservation(ctx, retryInterval, cancelChanged, cancelCompleted, cancelObserved, &completionWakeUsed); err != nil {
				return harness.Result{}, err
			}
			// Saturate without overflowing even for a very large fixture interval.
			retryInterval += min(retryInterval, h.adapter.pollInterval-retryInterval)
			continue
		}
		if err != nil || r.Status != 200 || decode(r.Body, &observed) != nil || !validRun(observed, h.agentID, h.runID) {
			if err := ctx.Err(); err != nil {
				return harness.Result{}, err
			}
			return harness.Result{}, errors.New("Cursor run observation unresolved")
		}
		// A valid nonterminal read cannot renew cancellation wakes. Once
		// confirmation retries have begun backing off, nonterminal reads
		// advance that backoff too: flapping failures are not recovery.
		if !cancelObserved {
			retryInterval = min(h.adapter.pollInterval, 25*time.Millisecond)
		} else if retryInterval > min(h.adapter.pollInterval, 25*time.Millisecond) {
			retryInterval += min(retryInterval, h.adapter.pollInterval-retryInterval)
		}
		state := harness.StateUnknown
		switch observed.Status {
		case "FINISHED":
			state = harness.StateSucceeded
		case "CANCELLED":
			state = harness.StateCancelled
		case "ERROR", "EXPIRED":
			state = harness.StateFailed
		}
		if state != harness.StateUnknown {
			// A validated terminal GET confirms exit even if ctx ended while
			// the response arrived. Context expiry only stops further polling.
			res := harness.Result{NativeSession: h.agentID, State: state, Usage: harness.NormalizeUsage(nil)}
			h.mu.Lock()
			cached := res
			h.terminal = &cached
			h.branches = append([]Branch(nil), observed.Git.Branches...)
			// Optional metadata cannot hold exit confirmation during cancel.
			// Cancel interrupts an in-flight usage call before its cancel RPC.
			fetchUsage := !h.cancelRequested
			usageCtx, cancelUsage := context.WithTimeout(ctx, 100*time.Millisecond)
			h.metadataCancel = cancelUsage
			h.mu.Unlock()
			if fetchUsage {
				usage := h.usage(usageCtx)
				h.mu.Lock()
				h.terminal.Usage = usage
				res.Usage = usage
				h.mu.Unlock()
			}
			cancelUsage()
			res.Usage = harness.NormalizeUsage(res.Usage)
			return res, nil
		}
		if err := h.nextObservation(ctx, h.adapter.pollInterval, cancelChanged, cancelCompleted, cancelObserved, &completionWakeUsed); err != nil {
			return harness.Result{}, err
		}
	}
}

func transientObservation(r Response, err error) bool {
	if err != nil {
		return !errors.Is(err, errResponseTooLarge)
	}
	if r.Status >= 500 && r.Status <= 599 {
		return true
	}
	var rejected struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return r.Status == 429 && decode(r.Body, &rejected) == nil && rejected.Error.Code == "rate_limit_exceeded"
}

// A first cancel request starts confirmation promptly. Allow one failed
// completion wake across the entire confirmation phase. A later accepted RPC
// can also wake observation; it is retained, so it cannot recur. Other retries
// leave both timers intact, even if valid reads alternate with failures.
func (h *Handle) nextObservation(ctx context.Context, interval time.Duration, changed <-chan struct{}, completed uint64, cancelObserved bool, completionWakeUsed *bool) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case <-changed:
			h.mu.Lock()
			firstCancel := h.cancelRequested && !cancelObserved
			completion := h.cancelCompleted != completed
			accepted := false
			if attempt := h.cancellation; attempt != nil {
				select {
				case <-attempt.done:
					accepted = attempt.err == nil
				default: // A reserved RPC is not accepted yet.
				}
			}
			changed = h.cancelChanged
			h.mu.Unlock()
			if firstCancel {
				return nil
			}
			if completion && (!*completionWakeUsed || accepted) {
				*completionWakeUsed = true
				return nil
			}
		}
	}
}

func (h *Handle) usage(ctx context.Context) *harness.Usage {
	unknown := harness.NormalizeUsage(nil)
	var payload struct {
		Runs []struct {
			ID    string `json:"id"`
			Usage struct {
				Input      int64 `json:"inputTokens"`
				Output     int64 `json:"outputTokens"`
				CacheRead  int64 `json:"cacheReadTokens"`
				CacheWrite int64 `json:"cacheWriteTokens"`
			} `json:"usage"`
		} `json:"runs"`
	}
	r, err := h.adapter.call(ctx, "GET", "/v1/agents/"+h.agentID+"/usage?runId="+url.QueryEscape(h.runID), nil)
	if err != nil || r.Status != 200 || decode(r.Body, &payload) != nil {
		return unknown
	}
	for _, v := range payload.Runs {
		u := v.Usage
		if v.ID == h.runID && u.Input >= 0 && u.Output >= 0 && u.CacheRead >= 0 && u.CacheWrite >= 0 &&
			u.CacheRead <= math.MaxInt64-u.Input && u.CacheWrite <= math.MaxInt64-u.Input-u.CacheRead {
			input := u.Input + u.CacheRead + u.CacheWrite
			if input != 0 || u.Output != 0 {
				return &harness.Usage{Kind: harness.UsageQuota, InputTokens: input, OutputTokens: u.Output, Provider: "cursor"}
			}
		}
	}
	return unknown
}
