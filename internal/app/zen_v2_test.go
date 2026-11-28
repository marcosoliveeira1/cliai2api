package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// zenRecordingTransport answers every request in-process (no network) and
// records what the gateway sent.
type zenRecordingTransport struct {
	mu      sync.Mutex
	reqs    []*http.Request
	bodies  [][]byte
	respond func(r *http.Request) (int, string)
}

func (t *zenRecordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	t.mu.Lock()
	t.reqs = append(t.reqs, r)
	t.bodies = append(t.bodies, body)
	t.mu.Unlock()
	status, out := t.respond(r)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewReader([]byte(out))),
		Request:    r,
	}, nil
}

const zenV2ToolCallSSE = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"WIRE\",\"arguments\":\"{}\"}}]}}]}\n\n" +
	"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
	"data: [DONE]\n\n"

// With the official /zen base, free chat goes to the v2 /inference origin
// under the OpenAI family route, with the 2.x header set (no
// x-opencode-request) and the 2.x completion ceiling.
func TestZenFreeChatUsesV2InferenceLane(t *testing.T) {
	rt := &zenRecordingTransport{respond: func(r *http.Request) (int, string) {
		return http.StatusOK, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	}}
	client := NewZenClientWithPool(poolWithKeys("zen-key-a"), DefaultZenBaseURL)
	client.Client = &http.Client{Transport: rt}

	resp, acct, err := client.Chat(context.Background(), zenChatReq("opencode/nemotron-3-ultra-free"))
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	resp.Body.Close()
	if acct != anonymousAccount {
		t.Fatalf("acct = %+v, want anonymous", acct)
	}
	if len(rt.reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(rt.reqs))
	}
	r := rt.reqs[0]
	if got := r.URL.String(); got != "https://opencode.ai/inference/openai/v1/chat/completions" {
		t.Fatalf("url = %q, want the v2 /inference openai route", got)
	}
	if r.Header.Get("x-opencode-request") != "" {
		t.Errorf("x-opencode-request sent on v2 lane: %q", r.Header.Get("x-opencode-request"))
	}
	if got := r.Header.Get("User-Agent"); got != zenV2UserAgent {
		t.Errorf("User-Agent = %q, want %q", got, zenV2UserAgent)
	}
	if r.Header.Get("x-opencode-session-id") == "" || r.Header.Get("x-opencode-session") != r.Header.Get("x-opencode-session-id") {
		t.Errorf("v2 session headers = %q / %q", r.Header.Get("x-opencode-session"), r.Header.Get("x-opencode-session-id"))
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+zenAnonymousKey {
		t.Errorf("auth = %q, want the public credential", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(rt.bodies[0], &payload); err != nil {
		t.Fatalf("body: %v", err)
	}
	if got, _ := payload["max_completion_tokens"].(float64); got != zenV2CompletionLimit {
		t.Errorf("max_completion_tokens = %v, want %d", payload["max_completion_tokens"], zenV2CompletionLimit)
	}
}

// Keyed paid traffic stays on /zen with the 1.x header set.
func TestZenPaidChatStaysOnV1Lane(t *testing.T) {
	rt := &zenRecordingTransport{respond: func(r *http.Request) (int, string) {
		return http.StatusOK, zenOKBody
	}}
	client := NewZenClientWithPool(poolWithKeys("zen-key-a"), DefaultZenBaseURL)
	client.Client = &http.Client{Transport: rt}

	resp, _, err := client.Chat(context.Background(), zenChatReq("opencode/deepseek-v4-flash"))
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	resp.Body.Close()
	r := rt.reqs[0]
	if got := r.URL.String(); got != "https://opencode.ai/zen/v1/chat/completions" {
		t.Fatalf("url = %q, want the v1 /zen route", got)
	}
	if r.Header.Get("x-opencode-request") == "" {
		t.Errorf("x-opencode-request missing on v1 lane")
	}
}

// A configured anonymous origin wins, and an empty override restores the
// default derived from the keyed base.
func TestZenAnonymousBaseURLOverride(t *testing.T) {
	client := NewZenClientWithPool(poolWithKeys("zen-key-a"), DefaultZenBaseURL)
	if got := client.AnonymousBaseURL(); got != DefaultZenAnonymousBaseURL {
		t.Fatalf("default = %q, want %q", got, DefaultZenAnonymousBaseURL)
	}
	client.SetAnonymousBaseURL("https://relay.example/inference/")
	if got := client.AnonymousBaseURL(); got != "https://relay.example/inference" {
		t.Fatalf("override = %q", got)
	}
	client.SetAnonymousBaseURL("")
	client.SetBaseURL("https://mirror.example/zen")
	if got := client.AnonymousBaseURL(); got != "https://mirror.example/zen" {
		t.Fatalf("custom base default = %q, want the keyed base", got)
	}
}

// A tool call the upstream reports under the opaque wire name reaches the
// client under the name it declared.
func TestZenFreeStreamRestoresClientToolNames(t *testing.T) {
	req := zenChatReq("opencode/nemotron-3-ultra-free")
	req.Tools = []Tool{{Type: "function", Function: ToolFunction{
		Name: "my_tool", Description: "mine", Parameters: map[string]any{"type": "object"},
	}}}
	probe := cloneZenChatRequest(req)
	probe.Model = "nemotron-3-ultra-free"
	wire := shapeZenFreeRequest(probe, false).renames.toWire["my_tool"]
	if wire == "" {
		t.Fatalf("no wire name for my_tool")
	}

	rt := &zenRecordingTransport{respond: func(r *http.Request) (int, string) {
		return http.StatusOK, strings.ReplaceAll(zenV2ToolCallSSE, "WIRE", wire)
	}}
	client := NewZenClientWithPool(poolWithKeys("zen-key-a"), DefaultZenBaseURL)
	client.Client = &http.Client{Transport: rt}

	resp, _, err := client.Chat(context.Background(), req)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(data), wire) || !strings.Contains(string(data), `"name":"my_tool"`) {
		t.Fatalf("stream not restored:\n%s", data)
	}
	if strings.Contains(string(rt.bodies[0]), `"my_tool"`) {
		t.Fatalf("client tool name leaked to upstream body")
	}
}

// Unmodelled request fields survive the decode/marshal round trip, and a
// modelled field wins over a stale extra.
func TestChatRequestPreservesExtras(t *testing.T) {
	in := `{"model":"m","messages":[],"temperature":0.2,"reasoning_effort":"high","response_format":{"type":"json_object"}}`
	var req ChatRequest
	if err := json.Unmarshal([]byte(in), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	req.Model = "m2"
	out, err := json.Marshal(&req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(out, &decoded)
	if decoded["model"] != "m2" || decoded["temperature"] != 0.2 || decoded["reasoning_effort"] != "high" {
		t.Fatalf("round trip lost fields: %s", out)
	}
	if rf, _ := decoded["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("response_format lost: %s", out)
	}
}

// A free-model quota 429 must not cool the keyed account down: the same key
// still serves paid models.
func TestZenFreeUsageLimitDoesNotCoolDownAccount(t *testing.T) {
	const body = `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached."}}`
	fake := newZenFake(t, func(call int, r *http.Request) (int, map[string]string, string) {
		return http.StatusTooManyRequests, map[string]string{"Retry-After": "16000"}, body
	})
	pool := poolWithKeys("zen-key-a")
	client := NewZenClientWithPool(pool, fake.srv.URL)

	_, _, err := client.Chat(context.Background(), zenChatReq("opencode/deepseek-v4.1-flash-free"))
	if apiErr := asUpstreamErr(t, err); apiErr.Code != zenFreeUsageLimitCode {
		t.Fatalf("code = %q, want %q", apiErr.Code, zenFreeUsageLimitCode)
	}
	if pool.EarliestRateLimitWait(time.Now()) > 0 {
		t.Fatalf("account cooled down by a free-model quota 429")
	}
	if acct := pool.Acquire(); acct == nil {
		t.Fatalf("account not acquirable after free-model quota 429")
	}
}

// A synthesized session decodes to a recent date: the free tier answers a
// session dated far from now (the old hash-derived 1970 one) with a
// "Free usage limit reached" 429 on every request.
func TestCanonicalSessionIDHasRecentTimestamp(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
	zenNow = func() time.Time { return now }
	defer func() { zenNow = time.Now }()
	for _, seed := range []string{"a", "b", "conversation-42", "ses_legacy"} {
		id := canonicalizeSessionID(seed)
		if !descendingTimePartPattern.MatchString(id[4:16]) {
			t.Fatalf("%s: time part %q not descending()", seed, id[4:16])
		}
		raw, _ := hex.DecodeString(id[4:16])
		var v uint64
		for _, b := range raw {
			v = v<<8 | uint64(b)
		}
		ms := int64((^v & 0xFFFFFFFFFFFF) >> 12) // low 36 bits of the ms timestamp
		nowMs := now.UnixMilli() & (1<<36 - 1)
		diff := nowMs - ms
		if diff < 0 {
			diff += 1 << 36
		}
		if time.Duration(diff)*time.Millisecond > zenSessionTimestampWindow+24*time.Hour {
			t.Fatalf("%s: session dated %v before now", seed, time.Duration(diff)*time.Millisecond)
		}
		if canonicalizeSessionID(seed) != id {
			t.Fatalf("%s: not stable", seed)
		}
	}
}
