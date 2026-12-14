package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultZenBaseURL is the OpenCode Zen endpoint all Zen upstream calls go
// through unless overridden via SetBaseURL (tests point it at httptest fakes).
const defaultZenBaseURL = "https://opencode.ai/zen"

// zenAnonymousKey is the DEFAULT shared credential the Zen free tier expects.
// Free-tier models reject real account keys with permission_denied ("can
// only be used from within OpenCode"); anonymous requests carry this key plus
// the standard CLI identity headers. Keyed accounts stay as fallback when the
// anonymous attempt fails.
//
// This value is the opencode CLI's embedded free-tier credential, which the
// upstream rotates (it was "public"; a live capture on 2026-10-13 showed the
// current CLI no longer uses that literal). It is therefore overridable at
// runtime without a recompile via ZEN_ANONYMOUS_KEY / gateways.zen.anonymous_key
// (see ZenClient.SetAnonymousKey); this constant is only the fallback default.
const zenAnonymousKey = "public"

// anonymousAccount stands in for the default credential in logs and usage
// counters. It is never a member of any pool. A client with an overridden
// anonymous key builds its own labelled account instead (see SetAnonymousKey).
var anonymousAccount = newAccount("anonymous(free-tier)", zenAnonymousKey, true, 0)

// ZenClient sends requests to the OpenCode Zen upstream, rotating across the
// accounts in its pool and failing over on account-scoped errors. It mirrors
// the CCClient failover loop shape, except the 4xx semantics follow
// isNonRetryableClientResponse (issues §5): 400–499 except 401/403/429 end the
// attempt without rotating or cooling the key; 402 even clears failures via
// RecordSuccess. Failover only happens while the client response is still
// unwritten — once a stream starts, it is never replayed.
type ZenClient struct {
	pool   *AccountPool
	Base   string
	Client *http.Client

	// anonBase overrides the free-tier origin; empty derives it from Base
	// (see zenDefaultAnonymousBaseURL). The keyed lane keeps Base, which
	// speaks the v1 /zen shape.
	anonBase string

	// anonymousKey is the credential used for the free-tier lane and
	// anonAccount is its logging/usage stand-in. They default to the package
	// defaults and are replaced by SetAnonymousKey when overridden.
	anonymousKey string
	anonAccount  *Account
	// skipAnonymous disables the free-tier lane entirely: *-free models are
	// served only from keyed accounts.
	skipAnonymous bool

	// baseURLMu guards Base, which the admin API can update at runtime.
	baseURLMu sync.RWMutex
	// anonBaseMu guards anonBase, which startup wires from config.
	anonBaseMu sync.RWMutex
}

var _ Gateway = (*ZenClient)(nil)

func NewZenClientWithPool(pool *AccountPool, baseURL string) *ZenClient {
	if baseURL == "" {
		baseURL = defaultZenBaseURL
	}
	return &ZenClient{
		pool:         pool,
		Base:         baseURL,
		Client:       &http.Client{Timeout: 600 * time.Second},
		anonymousKey: zenAnonymousKey,
		anonAccount:  anonymousAccount,
	}
}

// zenDefaultAnonymousBaseURL picks the free-tier origin when none is
// configured: the official v2 /inference lane when the keyed base is the
// official /zen origin, otherwise the keyed base itself. A custom origin (a
// relay, a mirror, a test fake) is never silently bypassed for the real
// opencode.ai endpoint.
func zenDefaultAnonymousBaseURL(baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || base == DefaultZenBaseURL {
		return DefaultZenAnonymousBaseURL
	}
	return base
}

// SetAnonymousBaseURL overrides the free-tier origin. An empty URL restores
// the default derived from the keyed base (see zenDefaultAnonymousBaseURL).
func (z *ZenClient) SetAnonymousBaseURL(url string) {
	url = strings.TrimSpace(url)
	z.anonBaseMu.Lock()
	defer z.anonBaseMu.Unlock()
	z.anonBase = strings.TrimRight(url, "/")
}

// AnonymousBaseURL returns the free-tier origin: the override when set,
// otherwise the default derived from the current keyed base.
func (z *ZenClient) AnonymousBaseURL() string {
	z.anonBaseMu.RLock()
	override := z.anonBase
	z.anonBaseMu.RUnlock()
	if override != "" {
		return override
	}
	return zenDefaultAnonymousBaseURL(z.BaseURL())
}

// SetAnonymousKey overrides the free-tier credential at startup. An empty key
// keeps the default. The override never leaks into logs: the stand-in account
// is labelled generically, not by the key value.
func (z *ZenClient) SetAnonymousKey(key string) {
	if key == "" || key == z.anonymousKey {
		return
	}
	z.anonymousKey = key
	z.anonAccount = newAccount("anonymous(free-tier)", key, true, 0)
}

// SkipAnonymousLane disables the free-tier anonymous lane so *-free models
// are served only from keyed accounts.
func (z *ZenClient) SkipAnonymousLane() {
	z.skipAnonymous = true
}

func (z *ZenClient) Name() string        { return GatewayOpencode }
func (z *ZenClient) ModelPrefix() string { return OpencodePrefix }

// Pool returns the account pool, defaulting to an empty one when the client
// was built without accounts so Chat reports 503 no_accounts.
func (z *ZenClient) Pool() *AccountPool {
	if z.pool == nil {
		return NewAccountPool(nil)
	}
	return z.pool
}

func (z *ZenClient) BaseURL() string {
	z.baseURLMu.RLock()
	defer z.baseURLMu.RUnlock()
	return z.Base
}

func (z *ZenClient) SetBaseURL(url string) {
	z.baseURLMu.Lock()
	defer z.baseURLMu.Unlock()
	z.Base = url
}

// FetchModels returns the Zen raw catalog (unprefixed; prefix is applied at
// union time). Without an enabled account it contributes empty. Upstream
// failures degrade to empty — the caller logs the [WARN].
func (z *ZenClient) FetchModels() []ModelInfo {
	pool := z.Pool()
	primary := pool.Primary()
	if primary == nil || !primary.Enabled {
		return nil
	}
	client := z.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequest("GET", z.BaseURL()+"/v1/models", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+primary.APIKey)
	setZenHeaders(req.Header, primary.APIKey, DeriveZenRequestIDs(nil))
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var list struct {
		Object string      `json:"object"`
		Data   []ModelInfo `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil
	}
	return list.Data
}

// Chat posts the OpenAI body 1:1 to {base}/v1/chat/completions with the
// opencode/ prefix stripped and the CLI identity headers from T4 injected.
// The returned Account is the credential that produced the response or error.
func (z *ZenClient) Chat(ctx context.Context, req *ChatRequest) (*http.Response, *Account, error) {
	return z.ChatWithHeaders(ctx, req, nil)
}

// ChatWithHeaders preserves caller-provided Zen identity headers across
// requests so session affinity continues across conversation turns.
func (z *ZenClient) ChatWithHeaders(ctx context.Context, req *ChatRequest, inbound http.Header) (*http.Response, *Account, error) {
	out := *req
	if rest, ok := strings.CutPrefix(out.Model, OpencodePrefix); ok {
		out.Model = rest
	}
	family, known := classifyZenFamily(out.Model)
	if !known {
		log.Printf("[WARN] unknown zen model family %q, falling back to chat passthrough", out.Model)
	}

	// One session per logical request: failover retries keep the same IDs so
	// prompt-cache affinity holds across keys.
	ids := DeriveZenRequestIDs(inbound)
	free := IsFreeModel(out.Model)

	if family == zenFamilyResponses {
		return z.chatResponses(ctx, &out, req.Stream, ids, free)
	}
	return z.chatChat(ctx, &out, req.Stream, ids, free)
}

// chatChat runs the chat-completions lane. Free models are shaped per lane:
// the keyed /zen fallback speaks the 1.x shape, the anonymous /inference lane
// speaks the 2.x shape.
func (z *ZenClient) chatChat(ctx context.Context, req *ChatRequest, wantStream bool, ids ZenRequestIDs, free bool) (*http.Response, *Account, error) {
	keyedReq := cloneZenChatRequest(req)
	var keyedShape *zenShapedRequest
	if free {
		keyedShape = shapeZenFreeRequest(keyedReq, true)
	}
	keyedBody, err := json.Marshal(keyedReq)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal zen request: %w", err)
	}
	wantCollapse := keyedShape != nil && !wantStream

	// Free-tier lane: the upstream only serves *-free models to the shared
	// public credential. Try it before the keyed accounts.
	if free && !z.skipAnonymous {
		anonReq := cloneZenChatRequest(req)
		anonShape := shapeZenFreeRequest(anonReq, false)
		// The 2.x client puts this ceiling on every chat body; a caller's
		// own limit still wins.
		if anonReq.MaxTokens == 0 && anonReq.MaxCompletionTokens == 0 {
			anonReq.MaxCompletionTokens = zenV2CompletionLimit
		}
		anonBody, aerr := json.Marshal(anonReq)
		if aerr != nil {
			return nil, nil, fmt.Errorf("marshal zen request: %w", aerr)
		}
		if resp, acct, aerr := z.chatAnonymous(ctx, anonBody, ids, wantCollapse, req.Model, anonShape); aerr == nil {
			return resp, acct, nil
		} else {
			log.Printf("[WARN] anonymous free-tier attempt for %q failed, falling back to accounts: %v", req.Model, aerr)
		}
	}

	pool := z.Pool()
	attempts := pool.EnabledCount()
	if attempts == 0 {
		return nil, nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "no_accounts",
			Message: "no enabled zen accounts (gateway: zen)",
		}
	}

	var lastErr error
	var lastAcct *Account
	for attempt := 0; attempt < attempts; attempt++ {
		acct := pool.Acquire()
		if acct == nil {
			// Every enabled account is cooling down from a 429.
			break
		}
		lastAcct = acct
		resp, err := z.doChat(ctx, z.BaseURL(), keyedBody, acct.APIKey, ids, false)
		if err == nil {
			acct.RecordSuccess()
			if wantCollapse {
				collapsed, cerr := collapseStream(resp, req.Model)
				if cerr != nil {
					return nil, acct, cerr
				}
				return wrapZenToolNames(collapsed, keyedShape), acct, nil
			}
			return wrapZenToolNames(resp, keyedShape), acct, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, acct, err
		}
		if isNonRetryableClientResponse(err) {
			// Request-scoped failure: deterministic on every key, so staying
			// put preserves the pool. 402 even clears past failures.
			var apiErr *upstreamAPIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusPaymentRequired {
				acct.RecordSuccess()
			}
			return nil, acct, err
		}
		acct.RecordFailure(err)
		lastErr = err
		log.Printf("[WARN] account %s request failed, failing over: %v", acct.Name, err)
	}
	if lastErr != nil {
		return nil, lastAcct, lastErr
	}

	wait := pool.EarliestRateLimitWait(time.Now()).Round(time.Second)
	retryAfter := ""
	message := "all zen accounts are rate limited (gateway: zen)"
	if wait > 0 {
		retryAfter = strconv.FormatInt(int64(wait.Seconds()), 10)
		message += fmt.Sprintf("; next account available in %s", wait)
	}
	return nil, nil, &upstreamAPIError{
		Status:     http.StatusTooManyRequests,
		Type:       "rate_limit_error",
		Code:       "rate_limit_exceeded",
		Message:    message,
		RetryAfter: retryAfter,
	}
}

// chatAnonymous serves one chat-lane request through the shared public
// credential the free tier requires, on the v2 /inference origin. It mirrors
// the keyed success path (including stream collapse and tool-name restore)
// without touching any pool account.
func (z *ZenClient) chatAnonymous(ctx context.Context, body []byte, ids ZenRequestIDs, wantCollapse bool, model string, shape *zenShapedRequest) (*http.Response, *Account, error) {
	resp, err := z.doChat(ctx, z.AnonymousBaseURL(), body, z.anonymousKey, ids, true)
	if err != nil {
		return nil, z.anonAccount, err
	}
	z.anonAccount.RecordSuccess()
	if wantCollapse {
		collapsed, cerr := collapseStream(resp, model)
		if cerr != nil {
			return nil, z.anonAccount, cerr
		}
		return wrapZenToolNames(collapsed, shape), z.anonAccount, nil
	}
	return wrapZenToolNames(resp, shape), z.anonAccount, nil
}

// wrapZenToolNames restores the client tool names in a relayed response body.
func wrapZenToolNames(resp *http.Response, shape *zenShapedRequest) *http.Response {
	if resp == nil || shape == nil || shape.renames.empty() {
		return resp
	}
	resp.Body = io.NopCloser(newZenToolNameReader(resp.Body, shape.renames))
	resp.ContentLength = -1
	return resp
}

// cloneZenChatRequest copies the parts shaping mutates so the keyed and
// anonymous lanes can be shaped independently from the same caller request.
func cloneZenChatRequest(req *ChatRequest) *ChatRequest {
	if req == nil {
		return nil
	}
	out := *req
	out.Messages = append([]Message(nil), req.Messages...)
	out.Tools = append([]Tool(nil), req.Tools...)
	if req.StreamOptions != nil {
		options := *req.StreamOptions
		out.StreamOptions = &options
	}
	return &out
}

// isNonRetryableClientResponse reports whether an upstream error is
// deterministic per request: 400–499 except 401/403/429 would fail identically
// on every key, so the Zen path ends the attempt instead of failing over.
// Anything else (auth, rate limit, 5xx, transport) is worth retrying.
func isNonRetryableClientResponse(err error) bool {
	var upstreamErr *upstreamAPIError
	if !errors.As(err, &upstreamErr) {
		return false
	}
	return isNonRetryableStatus(upstreamErr.Status)
}

func isNonRetryableStatus(status int) bool {
	if status < http.StatusBadRequest || status > 499 {
		return false
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return false
	}
	return true
}

// bareModel strips the opencode/ prefix for upstream and display use.
func bareModel(model string) string {
	if rest, ok := strings.CutPrefix(model, OpencodePrefix); ok {
		return rest
	}
	return model
}

func (z *ZenClient) doChat(ctx context.Context, base string, body []byte, apiKey string, ids ZenRequestIDs, v2 bool) (*http.Response, error) {
	url := strings.TrimRight(base, "/") + "/v1/chat/completions"
	if v2 {
		url = zenUpstreamPath(base, "/v1/chat/completions")
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if v2 {
		setZenV2Headers(httpReq.Header, apiKey, ids)
	} else {
		setZenHeaders(httpReq.Header, apiKey, ids)
	}

	resp, err := z.Client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		return nil, normalizeUpstreamError(resp.StatusCode, errBody, resp.Header)
	}
	return resp, nil
}

// chatResponses runs the responses lane: POST {base}/v1/responses with
// failover, then translates the SSE into OpenAI chunks (stream) or folds it
// into chat.completion JSON (non-stream). Translation happens after failover
// so a 502 incomplete never rotates keys.
func (z *ZenClient) chatResponses(ctx context.Context, out *ChatRequest, wantStream bool, ids ZenRequestIDs, free bool) (*http.Response, *Account, error) {
	model := out.Model

	// Free-tier lane first, on the v2 /inference origin: the upstream only
	// serves *-free models to the shared public credential, and only in
	// official-agent shape. Keyed accounts stay as fallback (v1 shape).
	if free && !z.skipAnonymous {
		anonReq := cloneZenChatRequest(out)
		anonShape := shapeZenFreeRequest(anonReq, false)
		anonBody, err := chatRequestToResponses(anonReq, ids)
		if err != nil {
			return nil, nil, &invalidRequestError{message: "cannot convert chat request for Zen Responses: " + err.Error()}
		}
		if resp, acct, err := z.chatResponsesAnonymous(ctx, wantStream, anonBody, ids, model); err == nil {
			return wrapZenToolNames(resp, anonShape), acct, nil
		} else {
			log.Printf("[WARN] anonymous free-tier attempt for %q failed, falling back to accounts: %v", model, err)
		}
	}

	keyedReq := cloneZenChatRequest(out)
	var keyedShape *zenShapedRequest
	if free {
		keyedShape = shapeZenFreeRequest(keyedReq, true)
	}
	body, err := chatRequestToResponses(keyedReq, ids)
	if err != nil {
		return nil, nil, &invalidRequestError{message: "cannot convert chat request for Zen Responses: " + err.Error()}
	}

	pool := z.Pool()
	attempts := pool.EnabledCount()
	if attempts == 0 {
		return nil, nil, &upstreamAPIError{
			Status:  http.StatusServiceUnavailable,
			Type:    "server_error",
			Code:    "no_accounts",
			Message: "no enabled zen accounts (gateway: zen)",
		}
	}
	var lastErr error
	var lastAcct *Account
	for attempt := 0; attempt < attempts; attempt++ {
		acct := pool.Acquire()
		if acct == nil {
			break
		}
		lastAcct = acct
		resp, err := z.doResponses(ctx, z.BaseURL(), body, acct.APIKey, ids, false)
		if err == nil {
			acct.RecordSuccess()
			if wantStream {
				translated, terr := translateZenResponsesStream(resp, model)
				if terr != nil {
					return nil, acct, terr
				}
				return wrapZenToolNames(translated, keyedShape), acct, nil
			}
			aggregated, aerr := aggregateZenResponses(resp, model)
			if aerr != nil {
				return nil, acct, aerr
			}
			return wrapZenToolNames(aggregated, keyedShape), acct, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, acct, err
		}
		if isNonRetryableClientResponse(err) {
			var apiErr *upstreamAPIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusPaymentRequired {
				acct.RecordSuccess()
			}
			return nil, acct, err
		}
		acct.RecordFailure(err)
		lastErr = err
		log.Printf("[WARN] account %s request failed, failing over: %v", acct.Name, err)
	}
	if lastErr != nil {
		return nil, lastAcct, lastErr
	}

	wait := pool.EarliestRateLimitWait(time.Now()).Round(time.Second)
	retryAfter := ""
	message := "all zen accounts are rate limited (gateway: zen)"
	if wait > 0 {
		retryAfter = strconv.FormatInt(int64(wait.Seconds()), 10)
		message += fmt.Sprintf("; next account available in %s", wait)
	}
	return nil, nil, &upstreamAPIError{
		Status:     http.StatusTooManyRequests,
		Type:       "rate_limit_error",
		Code:       "rate_limit_exceeded",
		Message:    message,
		RetryAfter: retryAfter,
	}
}

// chatResponsesAnonymous serves one responses-lane request through the
// shared public credential the free tier requires, translating the SSE the
// same way the keyed path does.
func (z *ZenClient) chatResponsesAnonymous(ctx context.Context, wantStream bool, body []byte, ids ZenRequestIDs, model string) (*http.Response, *Account, error) {
	resp, err := z.doResponses(ctx, z.AnonymousBaseURL(), body, z.anonymousKey, ids, true)
	if err != nil {
		return nil, z.anonAccount, err
	}
	z.anonAccount.RecordSuccess()
	if wantStream {
		translated, terr := translateZenResponsesStream(resp, model)
		if terr != nil {
			return nil, z.anonAccount, terr
		}
		return translated, z.anonAccount, nil
	}
	aggregated, aerr := aggregateZenResponses(resp, model)
	if aerr != nil {
		return nil, z.anonAccount, aerr
	}
	return aggregated, z.anonAccount, nil
}

func (z *ZenClient) doResponses(ctx context.Context, base string, body []byte, apiKey string, ids ZenRequestIDs, v2 bool) (*http.Response, error) {
	url := strings.TrimRight(base, "/") + "/v1/responses"
	if v2 {
		url = zenUpstreamPath(base, "/v1/responses")
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if v2 {
		setZenV2Headers(httpReq.Header, apiKey, ids)
	} else {
		setZenResponsesHeaders(httpReq.Header, apiKey, ids)
	}

	resp, err := z.Client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		return nil, normalizeUpstreamError(resp.StatusCode, errBody, resp.Header)
	}
	return resp, nil
}
