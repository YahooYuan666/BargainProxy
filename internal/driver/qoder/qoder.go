// Package qoder implements the Alibaba Qoder channel: PAT onboarding, the
// COSY-signed chat protocol, live model catalogue, quota probe and daily
// check-in.
//
// The wire-level protocol files (crypto.go/chat.go/stream.go) are ported from
// the agentpoints2 reference (MIT). This file adapts that engine to the
// gateway's driver contract: no HTTP hop, no in-process account pool — the
// gateway pool owns scheduling and this driver owns the upstream session.
package qoder

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"bargainproxy/internal/config"
	"bargainproxy/internal/driver"
	"bargainproxy/internal/driver/streamx"
	"bargainproxy/internal/httpx"
	"bargainproxy/internal/ir"
	"bargainproxy/internal/model"
	"bargainproxy/internal/prompt"
	"bargainproxy/internal/uperr"
)

const (
	busyCode = "10605"

	// cosyVersion is the desktop app's worker-runtime version the gateway
	// speaks as, on the Cosy envelope (cosy-version) and in business.version.
	// BP-362 (plugins 0.2.75 cbd075ff26): Qoder CN updated and 1.1.69 — app
	// 0.4.8's runtime — now queues EVERY request of an account into the 10605
	// p2 line and never releases it, while the official app 0.5.20 (whose
	// runtime-info.json names 1.1.96-hotfix.8) answers the same account at
	// once. Raise it when the app moves, not when the CLI does.
	cosyVersion = "1.1.96-hotfix.8"

	// callCountCode is the nested subCode of Qoder's tool-call-quota wall
	// (BP-223; Zhengyuuuui/qoder2api 8d49aa6e): queued answers join the 10605
	// wait-and-repoll family, spent answers are a per-model hold — never the
	// credential verdict the 403 fallthrough used to produce.
	callCountCode = "CALL_COUNT_LIMIT"

	// Queue-wait contract (2026-10-21, qoder2api-hub #38/#57 parity): a 403 +
	// {"code":"10605","isQueued":true,"retryAfterSeconds":N} answer is the
	// upstream's QUEUEING PROTOCOL, not a rate limit — the official client
	// sleeps N seconds and retries the same request, with a total budget up to
	// an hour. Our previous handling (fixed 2s, one retry) turned every queue
	// round into a client-visible failure, which is why the
	// deepseek-v4.1-flash p1 binding kept failing. Defaults are the
	// reference's conservative budget: 3 rounds, 180s per round, 600s total,
	// plus 0–2s jitter so simultaneous wakeups do not stampede the queue.
	// Queue budget (2026-10-21 revision): the gateway now waits at most
	// queueWaitBudget in total, then hands the answer back to the client as
	// "busy, retry in N seconds". Measured queue behaviour: p50 3.3s, p95
	// 12.9s, tail up to 63s on very large sessions — so 30s covers >95% of
	// real waits while a parked minute-long request no longer looks like a
	// freeze. Reference gateways return 503 + Retry-After instead of holding
	// the connection (magpie-community/plugins packages/qoder).
	queueMaxRounds   = 3
	queueWaitMax     = 30 * time.Second
	queueWaitBudget  = 30 * time.Second
	defaultQueueWait = 30 * time.Second

	pathJobExchange = "/api/v1/jobToken/exchange"
	pathJobRefresh  = "/api/v1/jobToken/refresh"
	pathCheckStatus = "/sash/api/v1/me/daily-check-in/status"
	pathCheckClaim  = "/sash/api/v1/me/daily-check-in/claim"
	pathProElig     = "/sash/api/v1/me/pro-upgrade/eligibility"
	pathProClaim    = "/sash/api/v1/me/pro-upgrade/claim"
)

// Creds is the persisted PAT credential blob.
type Creds struct {
	PAT          string `json:"pat"`
	Name         string `json:"name"`
	MachineID    string `json:"machine_id"`
	MachineToken string `json:"machine_token"`
	MachineType  string `json:"machine_type"`
}

// ParseCreds decodes our canonical keys (and tolerates personal_token).
func ParseCreds(raw []byte) (*Creds, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("creds: %w", err)
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k]; ok {
				var s string
				if json.Unmarshal(v, &s) == nil && s != "" {
					return s
				}
			}
		}
		return ""
	}
	c := &Creds{
		PAT:          get("pat", "personal_token", "personalToken"),
		Name:         get("name", "nickname"),
		MachineID:    get("machine_id", "machineId"),
		MachineToken: get("machine_token", "machineToken"),
		MachineType:  get("machine_type", "machineType"),
	}
	if strings.TrimSpace(c.PAT) == "" {
		return nil, fmt.Errorf("pat missing")
	}
	return c, nil
}

// Marshal encodes the canonical credential blob.
func (c *Creds) Marshal() []byte {
	raw, _ := json.Marshal(c)
	return raw
}

// runtime is the in-memory session state for one account. Sessions are derived
// from the PAT, so a restart simply re-exchanges.
type runtime struct {
	mu            sync.Mutex
	renewing      bool
	creds         Creds
	uid           string
	userType      string
	securityOauth string
	refreshToken  string
	expireTimeMs  int64
	refreshedAt   time.Time
	bootstrapped  bool
	sess          *sessionContext
	// sessions carries the BP-111 aggregation state: stable per-conversation
	// session ids and per-turn task tuples. Lives per account with the rest
	// of the runtime.
	sessions *sessionTable

	bearerTok   string
	bearerExpMs int64

	// realm carries the per-account site config (BP-305): hosts, UMID
	// environment, campaigns origin. Resolved once in runtimeFor.
	realm realmConfig
}

// Driver implements driver.Driver for Qoder.
type Driver struct {
	cfg  config.QoderSettings
	http *http.Client // chat streams
	rpc  *http.Client // short signed calls
	// desktop mirrors cfg.DesktopProtocol: the official desktop-client header
	// family (BP-129, default off until an A/B probe).
	desktop bool

	mu sync.Mutex
	rt map[string]*runtime

	catMu sync.Mutex
	// cats caches the live model listing PER REALM (BP-305): CN and intl
	// listings are different documents with different model sets.
	cats  map[string]*ModelCatalog
	catAt map[string]time.Time

	// Device-fingerprint salt (see machineSalt): generated once, persisted in
	// the driver's data dir, never changed afterwards.
	saltOnce sync.Once
	saltVal  string

	// Check-in device identity read from Qoder's own helper (BP-237), cached
	// per uid for checkinIdentityTTL. Only the campaigns/check-in path reads
	// it; chat headers keep the derived identity.
	identMu    sync.Mutex
	identCache map[string]cachedIdentity
}

// New builds the driver.
func New(cfg config.QoderSettings, httpClient *http.Client) *Driver {
	if httpClient == nil {
		httpClient = httpx.ChatClient()
	}
	return &Driver{cfg: cfg, http: httpClient, rpc: httpx.RPCClient(), desktop: cfg.DesktopProtocol, rt: map[string]*runtime{}}
}

func (d *Driver) gatewayBase() string {
	if d.cfg.GatewayBase != "" {
		return strings.TrimRight(d.cfg.GatewayBase, "/")
	}
	return authBase
}

// rt-scoped bases (BP-305): every caller that holds a runtime serves the
// account's own realm.
func (rt *runtime) openAPIBase() string { return rt.realm.OpenAPI }
func (rt *runtime) gatewayBase() string { return rt.realm.Gateway }

// realmCfgFor resolves the realm config with the legacy CN config overrides
// applied (BP-305): the overrides keep steering the CN lane only; the intl
// hosts are constants of the upstream's own client.
func (d *Driver) realmCfgFor(realm string) realmConfig {
	rc := realmCfg(realm)
	if rc.Name == "cn" {
		if d.cfg.OpenBase != "" {
			rc.OpenAPI = strings.TrimRight(d.cfg.OpenBase, "/")
		}
		if d.cfg.GatewayBase != "" {
			rc.Gateway = strings.TrimRight(d.cfg.GatewayBase, "/")
		}
	}
	return rc
}

func (d *Driver) openAPIBase() string {
	if d.cfg.OpenBase != "" {
		return strings.TrimRight(d.cfg.OpenBase, "/")
	}
	return openBase
}

// Channel implements driver.Driver.
func (d *Driver) Channel() string { return model.ChannelQoder }

// Models implements driver.Driver: the static catalogue (the live list needs
// an account, which this interface does not carry).
func (d *Driver) Models(ctx context.Context) ([]string, error) {
	keys := make([]string, 0, len(DefaultModelMap))
	for k := range DefaultModelMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

// Stream implements driver.Driver.
func (d *Driver) Stream(ctx context.Context, call driver.ChatCall, emit driver.Emit) (*ir.ChatResponse, error) {
	rt, err := d.runtimeFor(call.Account)
	if err != nil {
		return nil, uperr.New(uperr.ClassAuth, 0, "qoder: %v", err)
	}
	var lastErr error
	// 10605 is the upstream's QUEUEING PROTOCOL, not a rate limit: the answer
	// carries retryAfterSeconds and the official client waits before resending
	// the SAME request. Two mechanisms, in order (BP-92):
	//
	//   1. Queue-status polling: ask /ask/queue/status with the request's
	//      request_set_id until the queue says the request is no longer
	//      queued, then resend with that same request_set_id — that identity
	//      is what makes Qoder treat the resend as the same queued request
	//      rather than a new one at the back of the line.
	//   2. If the status endpoint is missing or unreadable, fall back to the
	//      previous behaviour: sleep retryAfterSeconds and resend.
	//
	// Both are bounded by queueWaitBudget so a gateway request never parks for
	// an hour; past the budget the answer goes back to the client as a busy
	// signal with the wait the upstream asked for.
	queueRounds := 0
	var queueSpent time.Duration
	requestSetID := ""
	for attempt := 0; attempt < 1+queueMaxRounds; attempt++ {
		if err := d.ensureFreshSession(ctx, rt); err != nil {
			return nil, qoderError(err)
		}
		var usedSetID string
		res, emitted, err := d.streamOnce(ctx, rt, call, emit, requestSetID, &usedSetID)
		if err == nil {
			return res, nil
		}
		lastErr = err
		ue, _ := uperr.As(err)
		if ue == nil || emitted {
			return nil, err
		}
		switch {
		case ue.Class == uperr.ClassAuth && attempt == 0:
			if d.forceRefresh(ctx, rt) == nil {
				continue
			}
		case qoderQueueRetryable(ue.Class, ue.Message):
			wait := queueWaitSeconds(ue.Message)
			if wait <= 0 {
				return nil, err
			}
			if queueRounds >= queueMaxRounds || queueSpent+wait > queueWaitBudget {
				// Budget exhausted: hand the queue answer back to the client as
				// a busy signal WITH the wait the upstream asked for. The
				// gateway stops holding the connection (which is what the user
				// experiences as a freeze) and the client decides whether to
				// retry, switch model or give up.
				busy := uperr.New(uperr.ClassUpstreamBusy, 503,
					"qoder: queued, ask again in %s (%s)", wait.Round(time.Second), clip(ue.Message, 80))
				busy.ResetAt = time.Now().Add(wait)
				return nil, busy
			}
			// The resend must carry the same request_set_id the queued request
			// used (or, if the body named one, that one).
			if id := queueRequestSetID(ue.Message); id != "" {
				requestSetID = id
			} else {
				requestSetID = usedSetID
			}
			queueRounds++
			state, haveState := parseQueueState([]byte(extractJSONObject(ue.Message)))
			polled := false
			rt.mu.Lock()
			sess := rt.sess
			rt.mu.Unlock()
			if haveState && requestSetID != "" && sess != nil {
				deadline := time.Now().Add(minDuration(wait, queuePollBudget))
				if d.awaitQueue(ctx, rt.realm, sess, state, requestSetID, deadline) {
					polled = true
				} else if ctx.Err() != nil {
					return nil, qoderError(ctx.Err())
				} else {
					logQueueFallback("queue not ready or status unreadable")
				}
			}
			if !polled {
				// Fallback: the plain sleep the previous behaviour used.
				queueSpent += wait
				jitter := time.Duration(randIntN(2000)) * time.Millisecond
				log.Printf("qoder: upstream queued (%s) — waiting %s (round %d/%d, spent %s)",
					clip(ue.Message, 60), wait.Round(time.Second), queueRounds, queueMaxRounds,
					queueSpent.Round(time.Second))
				select {
				case <-ctx.Done():
					return nil, qoderError(ctx.Err())
				case <-time.After(wait + jitter):
				}
			}
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

func (d *Driver) streamOnce(ctx context.Context, rt *runtime, call driver.ChatCall, emit driver.Emit, requestSetID string, usedSetID *string) (*ir.ChatResponse, bool, error) {
	cat := d.getCatalog(ctx, rt)
	if err := guardRealmModel(cat, call.UpstreamModel, rt.realm); err != nil {
		return nil, false, err
	}
	body, display, qoderKey, toolsEnabled, setId, err := d.buildChatBody(call, rt, cat, requestSetID)
	if err != nil {
		return nil, false, err
	}
	if usedSetID != nil {
		*usedSetID = setId
	}
	encoded, err := gatewayEncode(body)
	if err != nil {
		return nil, false, uperr.New(uperr.ClassInternal, 0, "qoder: encode body: %v", err)
	}
	fullURL := rt.gatewayBase() + chatPath
	date := time.Now().Unix()
	rt.mu.Lock()
	sess := rt.sess
	rt.mu.Unlock()
	if sess == nil {
		return nil, false, uperr.New(uperr.ClassAuth, 0, "qoder: no session")
	}
	bearer := sess.buildBearer(date, encoded, sigPath(fullURL))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, strings.NewReader(encoded))
	if err != nil {
		return nil, false, err
	}
	req.Header = bearerHeaders(sess, date, bearer, "text/event-stream", true) // chat shape
	applyDesktopHeaders(req.Header, d.desktop)
	req.Header.Set("x-model-key", qoderKey)
	req.Header.Set("x-model-source", "system")
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, false, uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		ue := classifyQoder(resp.StatusCode, string(raw))
		httpx.ApplyRetryAfter(ue, resp.Header)
		// BP-304 (plugins qoder 0.2.64 #880): `400 unknown or disabled model`
		// on a listing-disabled key with the credits spent is the account's
		// daily quota, not a bad request — recast so the pool rests instead
		// of hammering a drained account every minute.
		return nil, false, d.recastCreditsOffModel(ctx, rt, ue)
	}
	streamBody := httpx.WatchIdle(resp.Body, httpx.IdleTimeout())
	defer streamBody.Close()

	reqID := "chatcmpl-" + newUUID()[:24]
	created := time.Now().Unix()
	var (
		textBuf    strings.Builder
		thinkBuf   strings.Builder
		toolFolder = streamx.NewToolFolder() // BP-320: id 分流+起始顺序重编号
		emitted    bool
		emitErr    error
		usageObj   *usage
	)
	plan := structuredOutputPlan(call.Request)
	inject := plan.Inject
	var structuredText strings.Builder
	acc := newStreamAccumulator(reqID, created, display, toolsEnabled && !inject, func(chunk string) {
		if emitErr != nil {
			return
		}
		payload := strings.TrimSpace(strings.TrimPrefix(chunk, "data: "))
		var c struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(payload), &c) != nil {
			return
		}
		for _, ch := range c.Choices {
			if ch.Delta.ReasoningContent != "" {
				thinkBuf.WriteString(ch.Delta.ReasoningContent)
				if err := emit(ir.StreamEvent{Kind: ir.EvThinking, Delta: ch.Delta.ReasoningContent}); err != nil {
					emitErr = err
					return
				}
				emitted = true
			}
			if ch.Delta.Content != "" {
				// Structured mode buffers prose until the forced
				// StructuredOutput call is seen: text before that call is
				// discarded, exactly as the upstream plugin does.
				if inject {
					structuredText.WriteString(ch.Delta.Content)
				} else {
					textBuf.WriteString(ch.Delta.Content)
					if err := emit(ir.StreamEvent{Kind: ir.EvText, Delta: ch.Delta.Content}); err != nil {
						emitErr = err
						return
					}
					emitted = true
				}
			}
			for _, tc := range ch.Delta.ToolCalls {
				// BP-320: fragment routing goes through the shared folder — a NEW
				// id at a used index opens a new call (upstream glue: qoder 0.2.65
				// #930, magpie 835439eb); a late id for an open id-less call fills
				// it instead of splitting. Renumbered from 0 in start order.
				fr := toolFolder.Add(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
				if inject {
					// The forced StructuredOutput call is the answer, not a
					// tool round: suppress every tool event.
					continue
				}
				if fr.Started {
					if err := emit(ir.StreamEvent{Kind: ir.EvToolStart, ToolIndex: fr.Slot, ToolCall: &ir.ToolCall{ID: fr.ID, Name: fr.Name}}); err != nil {
						emitErr = err
						return
					}
					emitted = true
				}
				if tc.Function.Arguments != "" {
					if err := emit(ir.StreamEvent{Kind: ir.EvToolArgs, ToolIndex: fr.Slot, Delta: tc.Function.Arguments}); err != nil {
						emitErr = err
						return
					}
					emitted = true
				}
			}
		}
	})

	sc := streamx.NewSplitScanner(streamBody) // BP-318: 粘帧 data 行在行级拆成多次 Scan
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	sawDone := false
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, emitted, uperr.New(uperr.ClassCanceled, 0, "qoder: stream canceled: %v", err)
		}
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		if isDoneLine(line) {
			sawDone = true
			break
		}
		if err := d.streamLineError(line); err != nil {
			return nil, emitted, err
		}
		delta := extractDelta(strings.TrimSpace(line[5:]))
		if delta.Usage != nil {
			usageObj = delta.Usage
		}
		if !delta.isEmpty() {
			acc.accept(delta)
			if emitErr != nil {
				return nil, emitted, emitErr
			}
		}
	}
	if err := sc.Err(); err != nil {
		if httpx.IdleFired(streamBody) {
			return nil, emitted, uperr.New(uperr.ClassUpstreamTimeout, 0, "qoder: stream stalled (no data for %s)", httpx.IdleTimeout())
		}
		if ctx.Err() != nil {
			return nil, emitted, uperr.New(uperr.ClassCanceled, 0, "qoder: stream canceled: %v", ctx.Err())
		}
		return nil, emitted, uperr.New(uperr.ClassTransport, 0, "qoder: stream read: %v", err)
	}
	if !sawDone && ctx.Err() == nil {
		return nil, emitted, uperr.New(uperr.ClassTransport, 0, "qoder: stream ended without [DONE] marker (connection truncated?)")
	}
	if sawDone {
		// BP-298: the loop broke on [DONE] — read the tail so the pooled
		// connection survives.
		httpx.Drain(streamBody)
	}
	// BP-222: the accumulator saw finish_reason "error" — a failed turn, not a
	// finished one. Fail the attempt before building a success-shaped response.
	if acc.failedFinish {
		return nil, emitted, uperr.NewFailedFinishTurn("qoder")
	}
	acc.flush()
	if emitErr != nil {
		return nil, emitted, emitErr
	}

	out := &ir.ChatResponse{Model: call.Request.Model, CreatedAt: created, Message: ir.Message{Role: ir.RoleAssistant}}
	out.Thinking = thinkBuf.String()
	if inject {
		// The forced tool call's arguments ARE the answer. Prose before the
		// call is discarded; if the model ignored the forcing and answered in
		// prose, that prose is the best JSON we have.
		answer := structuredArgsFromCalls(toolFolder.List())
		if answer == "" {
			answer = structuredText.String()
		}
		out.Message.Content = []ir.ContentPart{{Kind: "text", Text: answer}}
		out.StopReason = ir.StopEnd
		if answer != "" {
			if err := emit(ir.StreamEvent{Kind: ir.EvText, Delta: answer}); err != nil {
				return nil, emitted, err
			}
			emitted = true
		}
	} else {
		for _, c := range toolFolder.List() {
			out.Message.ToolCalls = append(out.Message.ToolCalls, ir.ToolCall{ID: c.ID, Name: c.Name, Arguments: c.Args})
		}
		out.Message.Content = []ir.ContentPart{{Kind: "text", Text: textBuf.String()}}
		out.StopReason = mapStop(acc.finalFinishReason())
	}
	if usageObj != nil {
		// BP-167: the upstream can silently bill a different model than the
		// one requested (qoder2api-hub #105: kmodel_latest recorded as auto).
		// A warn here makes the mismatch visible in the gateway log without
		// touching the wire. BP-207 (qoder2api-hub #113): the upstream often
		// answers a constant "auto", so the warn is rate-limited to one line
		// per (requested, billed) pair per hour.
		if usageObj.Model != "" && usageObj.Model != display && usageObj.Model != qoderKey && billedWarnOnce(display, usageObj.Model) {
			log.Printf("qoder: upstream billed a different model: requested=%s billed=%s (account=%s)",
				display, usageObj.Model, call.Account.ID)
		}
		u := irUsageFromUsageObj(usageObj)
		out.Usage = u
		if err := emit(ir.StreamEvent{Kind: ir.EvUsage, Usage: &u}); err != nil {
			return nil, emitted, err
		}
	}
	if err := emit(ir.StreamEvent{Kind: ir.EvDone, Stop: out.StopReason}); err != nil {
		return nil, emitted, err
	}
	return out, emitted, nil
}

// irUsageFromUsageObj maps the stream's usage frame onto the IR usage
// (BP-98 Qoder-7c): tokens, charged credits (CreditKnown gates the "no
// data" vs "0 spent" distinction), and the undiscounted strike-through
// price (CreditOriginal, gated the same way — a promotion's discount is
// invisible without it).
func irUsageFromUsageObj(uo *usage) ir.Usage {
	u := ir.Usage{
		InputTokens:  uo.PromptTokens,
		OutputTokens: uo.CompletionTokens,
		Credit:       uo.Credits,
		CreditKnown:  uo.Billable,
	}
	if uo.OriginalCredits > 0 {
		u.CreditOriginal = uo.OriginalCredits
		u.CreditOriginalKnown = true
	}
	if uo.PromptTokensDetails != nil {
		u.CachedInputTokens = uo.PromptTokensDetails.CachedTokens
		u.CacheKnown = true
	}
	if uo.CompletionTokensDetails != nil {
		u.ReasoningTokens = uo.CompletionTokensDetails.ReasoningTokens
	}
	return u
}

func mapStop(reason string) ir.StopReason {
	switch reason {
	case "length":
		return ir.StopLength
	case "tool_calls":
		return ir.StopToolUse
	default:
		return ir.StopEnd
	}
}

// absoluteExpire reads an absolute expiry (BP-202): a JSON number past 1e12
// is epoch millis, past 1e9 epoch seconds; a JSON string is parsed as a date.
// Anything else — absent, zero, garbage — is no answer and returns zero.
func absoluteExpire(raws ...json.RawMessage) time.Time {
	for _, r := range raws {
		if len(r) == 0 || string(r) == "null" {
			continue
		}
		var n int64
		if json.Unmarshal(r, &n) == nil {
			switch {
			case n >= 1e12:
				return time.UnixMilli(n)
			case n >= 1e9:
				return time.UnixMilli(n * 1000)
			}
			continue
		}
		var s string
		if json.Unmarshal(r, &s) == nil && s != "" {
			for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
				if ts, err := time.ParseInLocation(layout, s, time.Local); err == nil {
					return ts
				}
			}
		}
	}
	return time.Time{}
}

// billedWarnMemo backs billedWarnOnce: one mismatch warn per (requested,
// billed) pair per hour (BP-207, qoder2api-hub issue #113 — a constant "auto"
// billed model otherwise floods the log without adding information).
var billedWarnMemo sync.Map

func billedWarnOnce(requested, billed string) bool {
	key := requested + "|" + billed
	if v, ok := billedWarnMemo.Load(key); ok {
		if until, ok := v.(time.Time); ok && time.Now().Before(until) {
			return false
		}
	}
	billedWarnMemo.Store(key, time.Now().Add(time.Hour))
	return true
}

// qoderQueueRetryable reports whether a soft-rate answer should engage the
// wait-and-repoll machinery: the classic 10605 marker, or BP-223's
// CALL_COUNT_LIMIT queue wall.
func qoderQueueRetryable(class, msg string) bool {
	if class != uperr.ClassSoftRate {
		return false
	}
	return strings.Contains(msg, busyCode) || strings.Contains(msg, callCountCode)
}

// queueWaitSeconds parses the upstream queue answer's retryAfterSeconds.
// Returns 0 when the body is not a queue signal; a missing/invalid field
// falls back to defaultQueueWait (conservative 30s, reference parity).
func queueWaitSeconds(body string) time.Duration {
	low := strings.ToLower(body)
	if !strings.Contains(body, busyCode) && !strings.Contains(low, "isqueued") && !strings.Contains(low, "queue") {
		return 0
	}
	var env struct {
		RetryAfterSeconds any `json:"retryAfterSeconds"`
	}
	if err := json.Unmarshal([]byte(extractJSONObject(body)), &env); err == nil {
		switch v := env.RetryAfterSeconds.(type) {
		case float64:
			if v >= 1 {
				return clampQueueWait(time.Duration(v) * time.Second)
			}
		case string:
			if n, err := strconv.Atoi(v); err == nil && n >= 1 {
				return clampQueueWait(time.Duration(n) * time.Second)
			}
		}
	}
	return defaultQueueWait
}

// clampQueueWait caps one round at queueWaitMax.
func clampQueueWait(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Second
	}
	if d > queueWaitMax {
		return queueWaitMax
	}
	return d
}

// extractJSONObject returns the first {...} span of a body that may embed JSON
// inside an error envelope string.
func extractJSONObject(body string) string {
	start := strings.Index(body, "{")
	if start < 0 {
		return ""
	}
	return body[start:]
}

// streamLineError surfaces in-stream gateway errors (statusCodeValue >= 400 or
// {"success":false} bodies), including the 10605 queue-full signal.
func (d *Driver) streamLineError(line string) error {
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	var env struct {
		StatusCodeValue int    `json:"statusCodeValue"`
		Body            string `json:"body"`
	}
	if json.Unmarshal([]byte(payload), &env) != nil {
		return nil
	}
	busy := strings.Contains(env.Body, busyCode) || strings.Contains(env.Body, `"code":"10605"`)
	if env.StatusCodeValue >= 400 || busy || strings.Contains(env.Body, `"success":false`) {
		status := env.StatusCodeValue
		if busy {
			// BP-362: the disguised refusal — serviceAvailable:false with an
			// explicit queueCount 0 — is a wall wearing a queue (qoder2api-hub
			// c3bb164d01's single-variable A/B: waiting never releases it).
			// Fail the request instead of holding the connection for the
			// queue's whole budget.
			if queueRefusesService(env.Body) {
				return uperr.New(uperr.ClassBadRequest, 200,
					"qoder: upstream refused this request with a serviceAvailable:false queue envelope (queueCount 0): %s", clip(env.Body, 200))
			}
			return uperr.New(uperr.ClassSoftRate, 429, "qoder: gateway busy (10605): %s", clip(env.Body, 200))
		}
		return classifyQoder(status, env.Body)
	}
	return nil
}

// buildChatBody converts the IR request into the Qoder wire body.
func (d *Driver) buildChatBody(call driver.ChatCall, rt *runtime, cat *ModelCatalog, requestSetID string) ([]byte, string, string, bool, string, error) {
	payload, err := irPayload(call)
	if err != nil {
		return nil, "", "", false, "", uperr.New(uperr.ClassBadRequest, 400, "qoder: %v", err)
	}
	// Structured output: Qoder ignores a bare response_format, so the schema
	// becomes a forced StructuredOutput tool (or a system hint when it cannot
	// be forced). Runs before messages/tools are extracted.
	applyStructuredOutput(payload, structuredOutputPlan(call.Request))
	display, qoderKey, err := cat.resolveModel(call.UpstreamModel)
	if err != nil {
		return nil, "", "", false, "", uperr.New(uperr.ClassBadRequest, 400, "qoder: %v", err)
	}
	messages := extractMessages(payload["messages"])
	b := newRequestBody()
	nid := newUUID()
	b.RequestID = nid
	b.ChatRecordID = nid
	// The queue protocol recognises a resend as the SAME queued request only
	// when it carries the same request_set_id (BP-92). A fresh one each retry
	// puts the request at the back of the queue again, which is why a queued
	// binding used to keep failing.
	if requestSetID == "" {
		requestSetID = newUUID()
	}
	b.RequestSetID = requestSetID
	b.SessionID = newUUID()
	b.Stream = true
	rt.mu.Lock()
	ut := rt.userType
	rt.mu.Unlock()
	if ut == "" {
		ut = "personal_standard"
	}
	b.AliyunUserType = ut
	b.ModelConfig.Key = qoderKey
	b.ChatContext.Extra.ModelConfig.Key = qoderKey
	// BP-163: declare the model's real input ceiling on the top-level
	// model_config when the catalogue names one — without it the server
	// truncates at its ~200K default.
	if caps := cat.Caps[qoderKey]; caps != nil && caps.MaxInputTokens > 0 {
		b.ModelConfig.MaxInputTokens = caps.MaxInputTokens
	}

	effort, effErr := resolveReasoningEffort(payload)
	if effErr != nil {
		return nil, "", "", false, "", uperr.New(uperr.ClassBadRequest, 400, "qoder: %v", effErr)
	}
	effort = normalizeEffortAlias(effort)
	// Snap the requested effort to the nearest level the model names
	// (BP-98 Qoder-9; qoder2api-hub a80873ae #182): an unsupported level
	// passed through is ignored or refused upstream, silently drifting from
	// what the caller asked. A tie prefers the catalog's default gear. A
	// model with a known catalog entry but NO gear table only understands
	// none (thinking off): any other level is dropped instead of invented.
	if caps := cat.Caps[qoderKey]; caps != nil {
		if len(caps.Efforts) > 0 {
			effort = fitEffort(effort, caps.Efforts, caps.DefaultEffort)
		} else if effort != "" && effort != "none" {
			effort = ""
		}
	}
	params, perr := buildParameters(payload, effort, cat.maxOutputTokens(qoderKey))
	if perr != nil {
		return nil, "", "", false, "", uperr.New(uperr.ClassBadRequest, 400, "qoder: %v", perr)
	}
	b.Parameters = params
	// is_reasoning follows the catalog's capability: is_reasoning=false stays
	// false even when a level was requested (qoder2api-hub #182; the official
	// client sends no level for those models, the gateway still forwards the
	// caller's normalized level, a documented difference).
	reasoningOn := cat.reasoningDefault(qoderKey)
	if caps := cat.Caps[qoderKey]; caps != nil && !caps.IsReasoning {
		reasoningOn = false
	} else if effort != "" {
		reasoningOn = effort != "none"
	}
	b.ModelConfig.IsReasoning = reasoningOn
	b.ChatContext.Extra.ModelConfig.IsReasoning = reasoningOn

	prompt := extractLatestUserPrompt(messages)
	b.ChatContext.Text.Text = prompt
	b.ChatContext.Extra.OriginalContent.Text = prompt
	// BP-111 task aggregation: the whole user turn (its tool loop included)
	// shares ONE (request_set_id, business.id, begin_at, stage) tuple, the way
	// the official client sends it. A fresh tuple per wire call made 50 tool
	// round-trips read upstream as 50 tasks; the aggregate counts task heads,
	// and "Billing daily count exceeded" arrives sooner the more of them a
	// session creates (magpie 0.2.31, live). request_id/chat_record_id stay
	// per-request — they name THIS wire call, and the queue protocol keys its
	// resends on request_set_id, which now carries the task identity too (a
	// queued resend of the same turn rejoining its own task is correct).
	seed := call.Request.SessionKey
	if seed == "" {
		seed = sessionSeedOf(messages)
	}
	b.SessionID = rt.sessions.sessionIDFor(seed)
	task, stage := rt.sessions.taskFor(turnFingerprint(seed, prompt), taskNameFor(prompt), time.Now())
	b.RequestSetID = task.id
	b.Business.ID = task.id
	b.Business.BeginAt = task.begin
	b.Business.Name = task.name
	b.Business.Stage = stage
	// BP-276 (plugins 0.2.60 #692): the business record also names the model —
	// the server books billing from it, not from model_config. Same key.
	b.Business.ModelKey = qoderKey
	toolsEnabled := applyToolConfig(b, payload)
	b.Messages = buildQoderMessages(messages, prompt, toolsEnabled)
	markQoderCache(b.Messages)

	hasImages := false
	for _, m := range messages {
		if len(extractMessageImages(m)) > 0 {
			hasImages = true
			break
		}
	}
	if hasImages && !cat.VisionModels[display] {
		return nil, "", "", false, "", uperr.New(uperr.ClassBadRequest, 400,
			"qoder: image input is not supported by model %q", display)
	}
	if hasImages {
		b.ModelConfig.IsVL = true
		b.ChatContext.Extra.ModelConfig.IsVL = true
	}
	raw, err := marshalNoEscape(b)
	if err != nil {
		return nil, "", "", false, "", uperr.New(uperr.ClassInternal, 0, "qoder: marshal body: %v", err)
	}
	return raw, display, qoderKey, toolsEnabled, requestSetID, nil
}

// irPayload renders the IR request in the OpenAI shape the chat.go converters
// expect (messages array of interfaces, standard parameter keys).
func irPayload(call driver.ChatCall) (map[string]any, error) {
	req := call.Request
	msgs := make([]any, 0, len(req.Messages))
	// BP-308: images a tool returned (the Read tool's picture) have no slot in
	// an OpenAI tool message, whose content must be a plain string. Dropping
	// them made the model answer "the read returned no image data" — a blank
	// result with no error anywhere. Park them and re-attach to the next user
	// turn as ordinary multimodal parts.
	var pendingToolImages []any
	pendingToolLabel := ""
	flushToolImages := func() {
		if len(pendingToolImages) == 0 {
			return
		}
		parts := append([]any{map[string]any{"type": "text", "text": pendingToolLabel}}, pendingToolImages...)
		msgs = append(msgs, map[string]any{"role": string(ir.RoleUser), "content": parts})
		pendingToolImages, pendingToolLabel = nil, ""
	}
	for _, m := range req.Messages {
		// BP-360: a tool's images take their own message the moment the
		// model's next turn begins — not on the user's next line. magpie runs
		// showSeen() at the head of every assistant turn
		// (internal/gateway/chat.go:488). Parking them until the user speaks
		// re-attaches them to whatever the user says next; the client replays
		// the whole history every turn, so the pictures move forward with each
		// turn and read as freshly sent.
		if m.Role == ir.RoleAssistant {
			flushToolImages()
		}
		wire := map[string]any{"role": string(m.Role)}
		switch {
		case m.Role == ir.RoleTool:
			text := ir.TextOf(m.Content)
			var parked []any
			for _, p := range m.Content {
				if p.Kind == "image" && p.ImageB64 != "" {
					mime := p.ImageMIME
					if mime == "" {
						mime = "image/png"
					}
					parked = append(parked, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": "data:" + mime + ";base64," + p.ImageB64},
					})
				}
			}
			if len(parked) > 0 {
				// BP-337: say in the result itself that the pictures follow,
				// and name the call they came from when they do — see the
				// workbuddy driver for the full rationale (magpie's Chat
				// path, seeLater/showSeen).
				if strings.TrimSpace(text) != "" {
					text += "\n\n"
				}
				text += toolImageFollows(len(parked))
				pendingToolImages = append(pendingToolImages, parked...)
				pendingToolLabel = toolImageLabel(m.ToolName, m.ToolCallID)
			}
			wire["content"] = text
		case len(m.Content) == 1 && m.Content[0].Kind == "text":
			wire["content"] = m.Content[0].Text
			if m.Role == ir.RoleUser && len(pendingToolImages) > 0 {
				wire["content"] = append(append([]any{
					map[string]any{"type": "text", "text": pendingToolLabel},
				}, pendingToolImages...), map[string]any{"type": "text", "text": m.Content[0].Text})
				pendingToolImages, pendingToolLabel = nil, ""
			}
		case len(m.Content) > 0:
			parts := make([]any, 0, len(m.Content))
			for _, p := range m.Content {
				switch p.Kind {
				case "text":
					parts = append(parts, map[string]any{"type": "text", "text": p.Text})
				case "image":
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": "data:" + p.ImageMIME + ";base64," + p.ImageB64},
					})
				}
			}
			wire["content"] = parts
			if m.Role == ir.RoleUser && len(pendingToolImages) > 0 {
				wire["content"] = append(append([]any{
					map[string]any{"type": "text", "text": pendingToolLabel},
				}, pendingToolImages...), parts...)
				pendingToolImages, pendingToolLabel = nil, ""
			}
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{
					"id": tc.ID, "type": "function",
					"function": map[string]any{"name": tc.Name, "arguments": tc.Arguments},
				})
			}
			wire["tool_calls"] = tcs
		}
		if m.ToolCallID != "" {
			wire["tool_call_id"] = m.ToolCallID
		}
		// BP-172: an earlier assistant turn's thinking rides back as
		// reasoning_content — Qoder's own client sends it that way
		// (plugins qoder 0.2.42, ae48bf0), and without it the model never
		// sees what it thought before its tool calls.
		if m.Reasoning != "" && m.Role == ir.RoleAssistant {
			wire["reasoning_content"] = m.Reasoning
		}
		msgs = append(msgs, wire)
	}
	// A trailing tool result has no following user turn to carry its images.
	flushToolImages()
	payload := map[string]any{"model": call.UpstreamModel, "messages": msgs, "stream": true}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.MaxTokens > 0 {
		// chat.go's maxTokensField expects JSON-decoded types (float64); a Go
		// int would fail with "max_tokens must be a number".
		payload["max_tokens"] = float64(req.MaxTokens)
	}
	if len(req.Tools) > 0 {
		tools := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			fn := map[string]any{"name": t.Name}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if t.Parameters != nil {
				// Same schema hygiene the workbuddy lane gets (Coding2API
				// 94c9e68b COD-110 + Qoder-2API-Go 0f9dd867): a keyword the
				// upstream's RE2/schema parser refuses takes the WHOLE tools
				// array down, so one bad pattern costs every tool the client
				// declared. The coercion drops such keys instead (2026-12-09
				// scan; the workbuddy lane has done this since BP-335).
				params := t.Parameters
				if prompt.CoerceSchemaKeywordTypes(params) {
					log.Printf("qoder: normalized tool schema %q (illegal keyword values dropped)", t.Name)
				}
				fn["parameters"] = params
			}
			tools = append(tools, map[string]any{"type": "function", "function": fn})
		}
		payload["tools"] = tools
	}
	if req.ToolChoice != nil {
		payload["tool_choice"] = req.ToolChoice
	}
	if req.DisableParallel {
		payload["parallel_tool_calls"] = false
	}
	if len(req.Stop) > 0 {
		payload["stop"] = req.Stop
	}
	if req.RequestedEffort != "" {
		payload["reasoning_effort"] = req.RequestedEffort
	}
	return payload, nil
}

// --- sessions ---

func (d *Driver) runtimeFor(acc *model.Account) (*runtime, error) {
	if acc == nil {
		return nil, fmt.Errorf("no account")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if rt := d.rt[acc.ID]; rt != nil {
		return rt, nil
	}
	c, err := ParseCreds(acc.CredsJSON)
	if err != nil {
		return nil, err
	}
	changed := false
	if c.MachineID == "" || c.MachineToken == "" || c.MachineType == "" {
		// Derived device identity (2026-10-21): the machine code must be a
		// stable virtual device per ACCOUNT, not a random UUID. Random ids were
		// stable only while the stored credential lived, so every re-login
		// looked like a new device to upstream risk control. The seed is the
		// account's own identity plus this install's salt (see
		// deriveMachineIDs), so unrelated accounts never share a device and the
		// same account keeps one.
		seed := c.PAT
		if seed == "" {
			seed = acc.ID
		}
		m := deriveMachineIDs(patFingerprint(seed), d.machineSalt())
		c.MachineID, c.MachineToken, c.MachineType = m.machineID, m.machineToken, m.machineType
		changed = true
	}
	if changed {
		acc.CredsJSON = c.Marshal()
		acc.CredsDirty = true
	}
	rt := &runtime{creds: *c, realm: d.realmCfgFor(acc.Realm), sessions: newSessionTable()}
	d.rt[acc.ID] = rt
	return rt, nil
}

func (rt *runtime) needsRefreshLocked() bool {
	if rt.sess == nil {
		return true
	}
	if rt.expireTimeMs == 0 {
		return time.Since(rt.refreshedAt) > 30*time.Minute
	}
	// 30-minute lead (BP-98 Qoder-5): the renewal endpoint grants 2h, so the
	// old 2h lead made a refreshed session read as stale immediately and
	// every caller renewed again — the one-time refresh token spent per
	// request. 30min keeps the renewal ahead of expiry without eating the
	// whole grant.
	return time.Now().UnixMilli() > rt.expireTimeMs-30*60*1000
}

// ensureFresh serializes session renewal per runtime: the refresh token is
// one-time, so two renewals would spend it twice (magpie 0.2.30: "a refresh
// token is spent once, so two refreshes would spend it twice"). Renewals
// chain on renMu; a caller that acquires the lock after a completed renewal
// re-checks and finds the session fresh.
func ensureFresh(rt *runtime, fn func() error) error {
	rt.mu.Lock()
	for rt.renewing {
		// Another caller is renewing right now: wait for it and re-check.
		// A completed renewal makes the session fresh, so the waiter returns
		// nil without touching upstream (the refresh token is one-time —
		// racing it spends it twice, magpie 0.2.30 "a refresh token is spent
		// once, so two refreshes would spend it twice").
		rt.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		rt.mu.Lock()
		if rt.bootstrapped && !rt.needsRefreshLocked() {
			rt.mu.Unlock()
			return nil
		}
	}
	rt.renewing = true
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		rt.renewing = false
		rt.mu.Unlock()
	}()
	return fn()
}

func (d *Driver) ensureFreshSession(ctx context.Context, rt *runtime) error {
	return ensureFresh(rt, func() error {
		rt.mu.Lock()
		need := !rt.bootstrapped || rt.needsRefreshLocked()
		stale := need
		refresh := rt.refreshToken
		rt.mu.Unlock()
		if !need {
			return nil
		}
		// Renew first through the client's own endpoint (BP-98 Qoder-5,
		// magpie-community/plugins packages/qoder 0.2.30 refreshJob/renew):
		// a PAT exchange is a fresh sign-in and reads as one to upstream
		// risk control, while /api/v1/jobToken/refresh is the ordinary
		// renewal.
		if stale && rt.bootstrapped && refresh != "" {
			if err := d.refreshJobToken(ctx, rt, refresh); err == nil {
				return nil
			} else if ue, ok := uperr.As(err); ok && ue.Class != uperr.ClassAuth {
				// A transient refresh failure (network, 5xx): the PAT
				// exchange below is the fallback, not a reason to fail.
				log.Printf("qoder: job token refresh failed (%v); falling back to PAT exchange", err)
			}
			// An auth-class refresh refusal (lapsed refresh token) falls
			// through to the PAT exchange — the PAT lasts a year, the
			// refresh two days.
		}
		jt, err := d.exchangeJobToken(ctx, rt.realm, &rt.creds)
		if err != nil {
			return err
		}
		return d.applyJobToken(ctx, rt, jt)
	})
}

// refreshJobToken renews the job token pair through the openapi refresh
// endpoint (magpie 0.2.30 refreshJob): {token, refresh_token, expires_in},
// both halves required — a partial pair would orphan the next renewal. The
// renewed pair replaces the identity's tokens and the COSY session is
// rebuilt from it (the info blob embeds securityOauthToken/refreshToken).
func (d *Driver) refreshJobToken(ctx context.Context, rt *runtime, refreshToken string) error {
	body, _ := json.Marshal(map[string]any{"refresh_token": refreshToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.openAPIBase()+pathJobRefresh, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := d.rpc.Do(req)
	if err != nil {
		return uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder job token refresh: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return uperr.New(uperr.ClassAuth, resp.StatusCode, "qoder: refresh token lapsed: %s", clip(string(raw), 160))
	}
	if resp.StatusCode != http.StatusOK {
		return uperr.New(uperr.ClassTransport, resp.StatusCode, "qoder job token refresh: status %d: %s", resp.StatusCode, clip(string(raw), 160))
	}
	var out struct {
		Token     string `json:"token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		// BP-202 (plugins cc3f000): the expiry may also arrive as absolute
		// time, which has no unit ambiguity — number (seconds or millis) or
		// date string on any of the three names.
		ExpireTime json.RawMessage `json:"expire_time"`
		ExpiresAt  json.RawMessage `json:"expires_at"`
		ExpireAt   json.RawMessage `json:"expire_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return fmt.Errorf("qoder job token refresh: decode: %w", err)
	}
	if out.Token == "" || out.Refresh == "" {
		return fmt.Errorf("qoder job token refresh: incomplete token pair")
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.securityOauth = out.Token
	rt.refreshToken = out.Refresh
	// BP-202: absolute time wins (no unit to guess). The relative
	// expires_in is treated as milliseconds per the reference client
	// (plugins cc3f000) — our old code assumed seconds, which would have
	// parked the expiry ~1000x too far out and left renewal to the 401
	// fallback. Values that fit neither reading sensibly fall back to a
	// day; the parsed result is logged so a live response settles the
	// semantics on the first renewal.
	expiry := absoluteExpire(out.ExpireTime, out.ExpiresAt, out.ExpireAt)
	if expiry.IsZero() {
		if out.ExpiresIn >= 10_000_000 { // ≥ ~2.8h: only plausible as millis
			expiry = time.Now().Add(time.Duration(out.ExpiresIn) * time.Millisecond)
		} else if out.ExpiresIn >= 10_000 { // hours-scale number: seconds
			expiry = time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)
		} else {
			expiry = time.Now().Add(24 * time.Hour)
		}
	}
	log.Printf("qoder: job token renewed, expires at %s (expires_in=%d)", expiry.Format(time.RFC3339), out.ExpiresIn)
	rt.expireTimeMs = expiry.UnixMilli()
	rt.refreshedAt = time.Now()
	// Rebuild the COSY session from the renewed identity.
	sess, err := newSession(authIdentity{
		Name: rt.creds.Name, Aid: rt.uid, UID: rt.uid, UserType: rt.userType,
		SecurityOauthToken: out.Token, RefreshToken: out.Refresh,
	}, rt.creds.MachineID, rt.creds.MachineToken, rt.creds.MachineType)
	if err != nil {
		return err
	}
	rt.sess = sess
	return nil
}

func (d *Driver) applyJobToken(ctx context.Context, rt *runtime, jt map[string]any) error {
	name := toString(jt["name"])
	id := toString(jt["id"])
	ut := toString(jt["userType"])
	sec := toString(jt["securityOauthToken"])
	ref := toString(jt["refreshToken"])
	if ut == "" && id != "" {
		if u, err := d.fetchUserStatus(ctx, rt.realm, &rt.creds, id); err == nil {
			ut = u
		}
	}
	if ut == "" {
		rt.mu.Lock()
		ut = rt.userType
		rt.mu.Unlock()
	}
	if ut == "" {
		ut = "personal_standard"
	}
	sess, err := newSession(authIdentity{
		Name: name, Aid: id, UID: id, UserType: ut,
		SecurityOauthToken: sec, RefreshToken: ref,
	}, rt.creds.MachineID, rt.creds.MachineToken, rt.creds.MachineType)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	rt.sess = sess
	rt.uid = id
	rt.userType = ut
	rt.securityOauth = sec
	rt.refreshToken = ref
	rt.expireTimeMs = toInt64(jt["expireTime"])
	rt.refreshedAt = time.Now()
	rt.bootstrapped = true
	rt.mu.Unlock()
	return nil
}

func (d *Driver) forceRefresh(ctx context.Context, rt *runtime) error {
	jt, err := d.exchangeJobToken(ctx, rt.realm, &rt.creds)
	if err != nil {
		return err
	}
	return d.applyJobToken(ctx, rt, jt)
}

// Refresh implements driver.Refresher (background refresh task).
func (d *Driver) Refresh(ctx context.Context, acc *model.Account) error {
	rt, err := d.runtimeFor(acc)
	if err != nil {
		return uperr.New(uperr.ClassAuth, 0, "qoder: %v", err)
	}
	rt.mu.Lock()
	rt.bootstrapped = false
	rt.mu.Unlock()
	return qoderError(d.ensureFreshSession(ctx, rt))
}

// --- signed HTTP ---

type jobTokenInner struct {
	PersonalToken      string          `json:"personalToken"`
	SecurityOauthToken string          `json:"securityOauthToken,omitempty"`
	RefreshToken       string          `json:"refreshToken,omitempty"`
	NeedRefresh        bool            `json:"needRefresh,omitempty"`
	AuthInfo           json.RawMessage `json:"authInfo"`
}

type encodedPayload struct {
	Payload       string `json:"payload"`
	EncodeVersion string `json:"encodeVersion"`
}

func qoderCommonHeaders(c *Creds, date, sig string) http.Header {
	h := http.Header{}
	h.Set("cosy-machinetoken", c.MachineToken)
	h.Set("cosy-machinetype", c.MachineType)
	h.Set("login-version", "v2")
	h.Set("appcode", appCode)
	h.Set("accept", "application/json")
	h.Set("accept-encoding", "identity")
	h.Set("cosy-version", "0.1.43")
	h.Set("cosy-clienttype", "5")
	h.Set("date", date)
	h.Set("signature", sig)
	h.Set("content-type", "application/json")
	h.Set("cosy-machineid", c.MachineID)
	h.Set("user-agent", "Go-http-client/2.0")
	return h
}

// applyDesktopHeaders rewrites CLI-shaped headers into the official desktop
// client's family (Zhengyuuuui/qoder2api 2671a21): the model list unlocks
// smodel/cmodel/fast only for it. Config-gated (BP-129, default off) because
// it changes the account's client fingerprint — flip after an A/B probe.
func applyDesktopHeaders(h http.Header, desktop bool) {
	if !desktop {
		return
	}
	h.Set("cosy-clienttype", "10")
	h.Set("cosy-version", cosyVersion)
	h.Set("user-agent", "undici")
	h.Set("cosy-scene", "app")
	h.Set("cosy-business-product", "app")
}

// bearerHeaders builds the COSY-signed chat/model-list request headers.
// chat=true switches to the official client's chat shape (plugins qoder
// 0.2.41, #443, diffed against Qoder.app 0.4.3's prepareInferRequest): no
// forged machine token/type (the desktop sends its native device identity's
// umid, or nothing), plus Cosy-MachineHostname/Cosy-MachineOS. Listing,
// usage and queue status keep the shared prepareRequest set.
func bearerHeaders(sess *sessionContext, dateUnix int64, bearer, accept string, chat bool) http.Header {
	h := http.Header{}
	h.Set("cosy-data-policy", "AGREE")
	h.Set("content-type", "application/json")
	h.Set("cosy-machinetype", sess.machineType)
	h.Set("cosy-clienttype", "5")
	h.Set("cosy-date", strconv.FormatInt(dateUnix, 10))
	h.Set("cosy-user", sess.ident.UID)
	h.Set("cosy-key", sess.cosyKey)
	h.Set("accept", accept)
	h.Set("authorization", bearer)
	h.Set("accept-encoding", "identity")
	h.Set("cosy-version", "0.1.43")
	h.Set("cosy-machineid", sess.machineID)
	h.Set("cosy-machinetoken", sess.machineToken)
	h.Set("login-version", "v2")
	h.Set("user-agent", "Go-http-client/2.0")
	if chat {
		h.Del("cosy-machinetype")
		h.Del("cosy-machinetoken")
		if hn := qoderMachineHostname(); hn != "" {
			h.Set("cosy-machinehostname", hn)
		}
		h.Set("cosy-machineos", qoderMachineOS())
	}
	return h
}

// qoderMachineHostname renders os.Hostname the way Qoder's own wasm makes it
// safe: lowercase, invalid characters as '-', collapsed runs, at most 96
// characters; a name with nothing safe left falls back to a hash mark.
func qoderMachineHostname() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return ""
	}
	h := strings.ToLower(strings.TrimSpace(host))
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	safe := b.String()
	for strings.Contains(safe, "--") {
		safe = strings.ReplaceAll(safe, "--", "-")
	}
	safe = strings.Trim(safe, "-")
	if safe == "" {
		sum := sha256.Sum256([]byte(h))
		safe = hex.EncodeToString(sum[:8])
	}
	if len(safe) > 96 {
		safe = safe[:96]
	}
	return safe
}

// qoderMachineOS renders Cosy-MachineOS as `${arch}_${platform}`
// (Qoder.app 0.4.3 worker runtime: x64→x86_64, arm64→aarch64, ia32 stays).
func qoderMachineOS() string {
	arch := goruntime.GOARCH
	switch goruntime.GOARCH {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	case "386":
		arch = "ia32"
	}
	platform := goruntime.GOOS
	if goruntime.GOOS == "windows" {
		platform = "win32"
	}
	return arch + "_" + platform
}

func (d *Driver) postEncoded(ctx context.Context, url string, obj any, c *Creds) (map[string]any, error) {
	date := signDate()
	sig := signDateMD5(date)
	plain, err := marshalNoEscape(obj)
	if err != nil {
		return nil, err
	}
	body, err := gatewayEncode(plain)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = qoderCommonHeaders(c, date, sig)
	applyDesktopHeaders(req.Header, d.desktop)
	resp, err := d.rpc.Do(req)
	if err != nil {
		return nil, uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, classifyQoder(resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, uperr.New(uperr.ClassTransport, resp.StatusCode, "qoder: decode response: %v", err)
	}
	return out, nil
}

func (d *Driver) exchangeJobToken(ctx context.Context, rc realmConfig, c *Creds) (map[string]any, error) {
	inner, err := marshalNoEscape(jobTokenInner{PersonalToken: c.PAT, AuthInfo: json.RawMessage("{}")})
	if err != nil {
		return nil, err
	}
	return d.postEncoded(ctx, rc.Gateway+jobPath, encodedPayload{Payload: string(inner), EncodeVersion: "1"}, c)
}

func (d *Driver) fetchUserStatus(ctx context.Context, rc realmConfig, c *Creds, userID string) (string, error) {
	inner, err := marshalNoEscape(struct {
		UserID             string          `json:"userId"`
		PersonalToken      string          `json:"personalToken"`
		SecurityOauthToken string          `json:"securityOauthToken,omitempty"`
		RefreshToken       string          `json:"refreshToken,omitempty"`
		NeedRefresh        bool            `json:"needRefresh,omitempty"`
		AuthInfo           json.RawMessage `json:"authInfo"`
	}{UserID: userID, AuthInfo: json.RawMessage("{}")})
	if err != nil {
		return "", err
	}
	raw, err := d.postEncoded(ctx, rc.Gateway+statPath, encodedPayload{Payload: string(inner), EncodeVersion: "1"}, c)
	if err != nil {
		return "", err
	}
	return toString(raw["userType"]), nil
}

func (d *Driver) fetchModelCatalog(ctx context.Context, rc realmConfig, sess *sessionContext) (map[string]any, error) {
	full := rc.Gateway + modelPath
	dateUnix := time.Now().Unix()
	bearer := sess.buildBearer(dateUnix, "", sigPath(full))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	req.Header = bearerHeaders(sess, dateUnix, bearer, "application/json", false)
	applyDesktopHeaders(req.Header, d.desktop)
	resp, err := d.rpc.Do(req)
	if err != nil {
		return nil, uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, classifyQoder(resp.StatusCode, string(raw))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode model list: %w", err)
	}
	return out, nil
}

// --- quota / checkin ---

func (d *Driver) openBearer(ctx context.Context, rt *runtime) (string, error) {
	rt.mu.Lock()
	tok, exp := rt.bearerTok, rt.bearerExpMs
	rt.mu.Unlock()
	if tok != "" && (exp == 0 || time.Now().UnixMilli() < exp-10*60*1000) {
		return tok, nil
	}
	body, _ := marshalNoEscape(map[string]string{"personal_token": rt.creds.PAT})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.openAPIBase()+pathJobExchange, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Go-http-client/2.0")
	resp, err := d.rpc.Do(req)
	if err != nil {
		return "", uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", classifyQoder(resp.StatusCode, string(raw))
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("exchange returned no token: %s", clip(string(raw), 120))
	}
	rt.mu.Lock()
	rt.bearerTok = out.Token
	if out.ExpiresIn > 0 {
		rt.bearerExpMs = time.Now().UnixMilli() + out.ExpiresIn
	}
	rt.mu.Unlock()
	return out.Token, nil
}

func deriveCheckinID(uid, salt string) string {
	sum := md5.Sum([]byte(salt + ":" + uid))
	return hex.EncodeToString(sum[:])
}

// checkinHeaders builds the campaigns/check-in header set. machineToken and
// machineType come from the account's derived device triple (BP-98 Qoder-2).
func checkinHeaders(bearer, uid, machineToken, machineType, identSource string, rc realmConfig) map[string]string {
	h := map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "application/json, text/plain, */*",
		"User-Agent":    campaignUserAgent,
		"Authorization": "Bearer " + bearer,
		"X-Request-ID":  deriveCheckinID(uid, "req") + fmt.Sprintf("-%06d", time.Now().UnixNano()%1e6),
		"X-Machine-ID":  deriveCheckinID(uid, "machine"),
		"X-Session-ID":  deriveCheckinID(uid, "session"),
		"Origin":        rc.Website,
		"Referer":       rc.Website + "/",
		// Device identity on the Cosy header family (BP-98 Qoder-2,
		// magpie-community/plugins packages/qoder 0.2.30 campaignCall):
		// Qoder CN moved the daily 100 credits to the desktop benefit center
		// and the campaigns list omits the CLAIM_BENEFIT entry unless the
		// request carries the account's device identity.
		"Cosy-ClientType": "10",
	}
	// Hub issue #10 (per-header isolation, MIT port): a MADE-UP device token
	// reads as a non-official client and the upstream silently filters the
	// daily-benefit campaign out of the list; sending NO machine pair at all
	// keeps the campaign visible. So the pair rides only when it is REAL
	// (runtime-info helper or a pinned config pair) — the derived fallback
	// sends nothing (BP-305).
	if identSource == "runtime-info" || identSource == "config" {
		if machineToken != "" {
			h["Cosy-MachineToken"] = machineToken
		}
		if machineType != "" {
			h["Cosy-MachineType"] = machineType
		}
	}
	return h
}

// campaignUserAgent reads as the client, not as a Go script (magpie 0.2.30
// campaignCall sends "Qoder"; a bare UA on the campaigns page reads as
// tooling).
const campaignUserAgent = "Qoder"

// toolImageCarrierFmt introduces the images a tool returned, once they have
// been moved onto a user turn (BP-308, BP-337). It NAMES the tool result the
// images belong to: a bare line read as a fresh user turn and had the model
// re-litigate who sent the pictures every request (2026-11-23
// deepseek-v4.1-flash on the workbuddy channel: eight turns of "the user is
// showing them back to me"). The shape follows magpie's Chat path
// (internal/gateway/chat.go seeLater / showSeen).
//
// toolImageCarrierFmt takes the tool name and the tool call id.
const toolImageCarrierFmt = "[From the result of %s (tool call %s):]"

// toolImageLabel is the carrier line naming the tool result the parked images
// came from. An unnamed result keeps a generic word rather than an empty slot.
func toolImageLabel(toolName, callID string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		name = "tool"
	}
	return fmt.Sprintf(toolImageCarrierFmt, name, callID)
}

// toolImageFollows announces, at the END of the tool message, that its
// result's images follow as the next message — so the model meets the
// pictures already knowing whose they are (BP-337).
func toolImageFollows(n int) string {
	if n == 1 {
		return "[The tool returned an image; it follows in the next message.]"
	}
	return fmt.Sprintf("[The tool returned %d images; they follow in the next message.]", n)
}

// campaignPath is where Qoder lists the account's campaigns — the daily
// credits among them (actionType CLAIM_BENEFIT) — and claims one
// (magpie 0.2.30 CAMPAIGNS).
const (
	campaignPath  = "/sash/api/v1/me/campaigns"
	campaignClaim = "/sash/api/v1/me/campaigns/%s/claim"
)

func (d *Driver) checkinJSON(ctx context.Context, method, url string, body []byte, uid, bearer string, rc realmConfig) (map[string]any, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, err
	}
	// The campaigns endpoints only offer the daily credits to a device Qoder's
	// own client registered (BP-237); the derived identity is an unknown
	// device there. See checkinIdentity for the precedence and why this is
	// scoped to the check-in path.
	mt, mty, src := d.checkinIdentity(ctx, uid, rc)
	for k, v := range checkinHeaders(bearer, uid, mt, mty, src, rc) {
		req.Header.Set(k, v)
	}
	resp, err := d.rpc.Do(req)
	if err != nil {
		return nil, uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusConflict {
		return map[string]any{"result": "ALREADY_CLAIMED"}, nil
	}
	if resp.StatusCode >= 400 {
		return nil, classifyQoder(resp.StatusCode, string(raw))
	}
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("decode %s: %w", url, err)
		}
	}
	return out, nil
}

// machineIdentityFor returns the Cosy device-identity pair for the account's
// derived virtual device (the same triple the chat calls sign with), or two
// empty strings when no salt is configured — the headers are then omitted
// and the campaigns list may omit the daily entry (BP-98 Qoder-2).
func (d *Driver) machineIdentityFor(uid string) (token, typ string) {
	m := deriveMachineIDs(patFingerprint(uid), d.machineSalt())
	return m.machineToken, m.machineType
}

// Checkin implements the daily check-in task (idempotent upstream).
//
// Two paths (BP-98 Qoder-2): the legacy daily-check-in endpoints first; when
// they stop describing the daily credit (Qoder CN moved it to the desktop
// benefit center — the 0.2.30 clients read it from the campaigns page), the
// campaigns list claims the CLAIM_BENEFIT campaign instead. A campaign
// already claimed is the day's done, one not active is inactive — never an
// error worth retrying.
func (d *Driver) Checkin(ctx context.Context, acc *model.Account) (checkedIn bool, credits int64, enable bool, err error) {
	rt, err := d.runtimeFor(acc)
	if err != nil {
		return false, 0, false, uperr.New(uperr.ClassAuth, 0, "qoder: %v", err)
	}
	bearer, err := d.openBearer(ctx, rt)
	if err != nil {
		return false, 0, false, qoderError(err)
	}
	rt.mu.Lock()
	uid := rt.uid
	rt.mu.Unlock()
	// BP-237: the device-identity helper keys on the account uid. A runtime
	// that has not bootstrapped yet leaves rt.uid empty; acc.UID is the
	// authoritative value the account was onboarded under.
	if uid == "" {
		uid = acc.UID
	}
	// Which identity the campaigns requests will carry: the real one read from
	// Qoder's helper, a pinned pair, or the derived (unknown-device) one. The
	// "no campaign" answer means different things per source, so it travels
	// with the result.
	_, _, identSource := d.checkinIdentity(ctx, uid, rt.realm)
	out, err := d.checkinJSON(ctx, http.MethodGet, rt.openAPIBase()+pathCheckStatus, nil, uid, bearer, rt.realm)
	if err != nil {
		// BP-305: the intl site 404s the legacy daily-check-in endpoints
		// (hub: the daily benefit lives on the campaigns platform there) —
		// fall through to campaigns exactly like the CN DISABLED case.
		if ue, ok := uperr.As(err); ok && ue.Status == http.StatusNotFound {
			return d.checkinCampaigns(ctx, uid, bearer, identSource, rt.realm)
		}
		return false, 0, false, qoderError(err)
	}
	switch status := toString(out["status"]); status {
	case "CLAIMED":
		return true, 0, true, nil
	case "DISABLED":
		// DISABLED is NOT "this account has no check-in programme" (BP-120).
		// Qoder CN retired the legacy daily-check-in endpoint and moved the
		// daily 100 credits into the desktop benefit centre, where the legacy
		// status endpoint answers DISABLED for everyone. Returning enable=false
		// here made the scheduler report "qoder checkin not available" every
		// day and never look at the campaigns page — which, read live on
		// 2026-10-26, carries an ACTIVE CLAIM_BENEFIT campaign
		// ("每天领 100 Credits", 每日 10:00 UTC+8 刷新, 30 天有效) whose
		// claimStatus was CLAIMED, i.e. the account HAD been claiming — just
		// never through us. Fall through to the campaigns path; it is the only
		// path that can still answer "claimable" on today's upstream.
		return d.checkinCampaigns(ctx, uid, bearer, identSource, rt.realm)
	case "CLAIMABLE":
		claim, cerr := d.checkinJSON(ctx, http.MethodPost, rt.openAPIBase()+pathCheckClaim, []byte("{}"), uid, bearer, rt.realm)
		if cerr != nil {
			return false, 0, false, qoderError(cerr)
		}
		if toString(claim["result"]) == "ALREADY_CLAIMED" {
			return true, 0, true, nil
		}
		if succ, ok := claim["success"].(bool); ok && !succ && claim["result"] == nil {
			return false, 0, false, fmt.Errorf("qoder checkin rejected: %s", clip(marshalCompact(claim), 160))
		}
		reward := toInt64(claim["rewardCredits"])
		// Pro upgrade pack is one-off; claim it best-effort after a fresh sign-in.
		if elig, eerr := d.checkinJSON(ctx, http.MethodGet, rt.openAPIBase()+pathProElig, nil, uid, bearer, rt.realm); eerr == nil {
			if ok, _ := elig["eligible"].(bool); ok {
				_, _ = d.checkinJSON(ctx, http.MethodPost, rt.openAPIBase()+pathProClaim, []byte("{}"), uid, bearer, rt.realm)
			}
		}
		return false, reward, true, nil
	default:
		// The legacy endpoint no longer describes the daily credit: read the
		// campaigns page the current client uses.
		return d.checkinCampaigns(ctx, uid, bearer, identSource, rt.realm)
	}
}

// checkinCampaigns claims the daily credits through the campaigns page the
// current Qoder client uses (magpie-community/plugins packages/qoder 0.2.30
// checkin): list /sash/api/v1/me/campaigns, find the active CLAIM_BENEFIT
// campaign, claim it. CLAIMED = the day's done; no active campaign =
// inactive (not an error).
//
// Response shapes are the CAMPAIGNS ones, not the legacy check-in ones
// (BP-124, magpie index.mjs native-checkin): a claim answers
// `status: "CLAIMED"` (top level or under data) with the reward in the
// NESTED benefit.amount — `rewardCredits` and a flat `benefit.amount` key
// belong to the retired daily-check-in endpoints, so reading them reported a
// successful claim as "+0 credits".
func (d *Driver) checkinCampaigns(ctx context.Context, uid, bearer, identSource string, rc realmConfig) (bool, int64, bool, error) {
	list, err := d.checkinJSON(ctx, http.MethodGet, rc.OpenAPI+campaignPath, nil, uid, bearer, rc)
	if err != nil {
		return false, 0, false, qoderError(err)
	}
	rawList, _ := list["campaigns"].([]any)
	now := time.Now().Unix()
	var claimables []map[string]any
	// BP-151: whether ANY daily-benefit campaign exists decides what "nothing
	// claimable" means. The benefit refreshes daily at 10:00 UTC+8 (read live,
	// 2026-10-26), and our check-in slot runs at 01:05 — hours BEFORE the
	// refresh. At that hour the campaign answers "not claimable yet", and
	// reporting that as a settled "not available" ok locked the day's later
	// slots (11:05, 21:05) behind the idempotency ledger: the daily credits
	// could then only ever be claimed by hand.
	benefitSeen := false
	for _, it := range rawList {
		c, ok := it.(map[string]any)
		if !ok || !campaignIsDaily(c) {
			continue
		}
		benefitSeen = true
		start := toInt64(c["startAt"])
		end := toInt64(c["endAt"])
		active := (start == 0 || start <= now) && (end == 0 || end > now)
		switch toString(c["claimStatus"]) {
		case "CLAIMABLE":
			if active {
				claimables = append(claimables, c)
			}
		case "CLAIMED":
			if active {
				// BP-174 (plugins 0.2.43, b7bbc9d): a CLAIMED campaign whose
				// window STARTED before today's 10:00 UTC+8 refresh is
				// YESTERDAY's share — the daily credits refresh at 10:00, so
				// a slot that runs before 10:00 (or one that only ever saw
				// yesterday's window) must not settle the day as done, or
				// today's share is lost to the idempotent ledger. Fall
				// through to the not-yet-claimable retryable answer and let
				// a later slot claim today's. Unknown startAt keeps the old
				// behaviour (the claim endpoint is idempotent anyway).
				if start > 0 && start < qoderDailyRefreshUnix(time.Unix(now, 0)) {
					break
				}
				return true, campaignBenefit(c), true, nil
			}
		}
	}
	if len(claimables) == 0 {
		if benefitSeen {
			// The programme exists but today's share is not on the counter
			// yet. NOT a settled answer: come back at a later slot.
			return false, 0, true, &campaignRetryableError{
				msg: "qoder campaigns: daily benefit exists but is not claimable yet — retry at a later slot",
			}
		}
		// No daily-benefit campaign AT ALL. Two very different causes share
		// this document shape (BP-237):
		//
		//   - the channel genuinely has no check-in programme right now, or
		//   - our request carried a device identity Qoder never issued, so it
		//     offered this "unknown device" nothing — the exact state that
		//     produced two weeks of misleading "not available" rows while the
		//     credits sat claimable for the real device.
		//
		// The second cause is actionable, so it must not be reported as a
		// settled "not available": say which identity was used and why it
		// matters. enable stays true (retryable) only for the identity case —
		// a later slot cannot fix it either, but a settled ok would hide it
		// from the panel and from the operator.
		if identSource == "derived" {
			return false, 0, true, &campaignRetryableError{
				msg: "qoder campaigns: no daily benefit offered to our device identity (" + identSource +
					") — Qoder only offers it to a device its own client registered; install Qoder CN or set channels.qoder.checkin_runtime_info",
			}
		}
		// A real device identity saw no campaign: this is the upstream's
		// answer for this device, and it is settled.
		return false, 0, false, nil
	}
	// Claim EVERY claimable daily campaign. Upstream (qoder2api-hub 27a3ca4a,
	// 2026-12-09 scan) sums all of them; the old code kept a single map, so a
	// second claimable campaign was silently overwritten and never paid.
	var total int64
	claimedAny, alreadyAny := false, false
	for _, c := range claimables {
		// The live document names the campaign `campaignId` (read 2026-11-01);
		// the fixture-shaped `id` is kept as a fallback. Reading only `id` made
		// every real claim fail with "campaign without id" — the campaign was
		// there and claimable, and we refused to name it.
		id := toString(c["campaignId"])
		if id == "" {
			id = toString(c["id"])
		}
		if id == "" {
			return false, total, true, fmt.Errorf("qoder campaigns: CLAIM_BENEFIT campaign without id")
		}
		claim, err := d.checkinJSON(ctx, http.MethodPost, rc.OpenAPI+fmt.Sprintf(campaignClaim, id), []byte("{}"), uid, bearer, rc)
		if err != nil {
			return false, total, false, qoderError(err)
		}
		if toString(claim["result"]) == "ALREADY_CLAIMED" {
			alreadyAny = true
			continue
		}
		// Success is the campaigns vocabulary: status == "CLAIMED" at the top
		// level or under data (magpie reads claim?.status ?? claim?.data?.status).
		// A response that names any OTHER status is a refusal, not a success —
		// treating it as one would record a check-in that never paid.
		doc := claim
		if inner, ok := claim["data"].(map[string]any); ok && toString(claim["status"]) == "" {
			doc = inner
		}
		said := toString(doc["status"])
		if said != "CLAIMED" {
			return false, total, false, fmt.Errorf("qoder campaigns claim rejected: %s", clip(marshalCompact(claim), 160))
		}
		reward := campaignBenefit(doc)
		if reward == 0 {
			reward = campaignBenefit(c)
		}
		total += reward
		claimedAny = true
	}
	if !claimedAny && alreadyAny {
		return true, 0, true, nil
	}
	// A fresh campaigns claim pays credits, so the task ledger must say so:
	// checkedIn=false + the reward rides the SAME "+N credits" phrasing the
	// legacy path uses, which is what taskRunCredits books into the ledger.
	// (Returning checkedIn=true here used to render "already checked in
	// today" — a landed +100 that read as if nothing had been claimed.)
	// The day is still settled: the ok status locks the later slots.
	return false, total, true, nil
}

// qoderDailyRefreshUnix is the start of TODAY's daily-credit window: 10:00
// UTC+8, fixed to the campaigns' own zone regardless of the host clock
// (BP-174; the refresh time was read live on 2026-10-26).
func qoderDailyRefreshUnix(now time.Time) int64 {
	loc := time.FixedZone("UTC+8", 8*3600)
	y, m, d := now.In(loc).Date()
	return time.Date(y, m, d, 10, 0, 0, 0, loc).Unix()
}

// campaignRetryableError marks "the programme exists but today's share is not
// on the counter yet". The task ledger records it as a failure — which is
// exactly what makes the day's LATER check-in slots (11:05, 21:05) retry it,
// instead of the first "not available" answer locking them out (BP-151).
type campaignRetryableError struct {
	msg string
}

func (e *campaignRetryableError) Error() string { return e.msg }

// campaignBenefit reads the NESTED benefit.amount (magpie:
// claim.benefit.amount ?? claim.data.benefit.amount ?? campaign.benefit.amount).
// The old flat-key read (`c["benefit.amount"]`) never matches anything: Go map
// keys are literal, and the upstream nests benefit as an object.
func campaignBenefit(m map[string]any) int64 {
	if b, ok := m["benefit"].(map[string]any); ok {
		return toInt64(b["amount"])
	}
	return 0
}

// campaignIsDaily reports whether a campaigns row is the daily CREDITS grant.
// qoder2api-hub 27a3ca4a (2026-12-09 scan): only `benefit.kind` "" or
// "CREDITS" is the daily share — a coupon/voucher row must not be claimed as
// if it paid credits, and it must not make "no daily campaign" look claimable.
// `actionType` is empty on some rows, so an empty type is accepted only when
// the row actually carries an amount.
func campaignIsDaily(c map[string]any) bool {
	if b, ok := c["benefit"].(map[string]any); ok {
		if kind := toString(b["kind"]); kind != "" && kind != "CREDITS" {
			return false
		}
	}
	switch toString(c["actionType"]) {
	case "CLAIM_BENEFIT":
		return true
	case "":
		return campaignBenefit(c) > 0
	default:
		return false
	}
}

// CatalogMap returns the live display-name -> upstream-key catalogue
// (diagnostics; the static fallback is not merged in).
func (d *Driver) CatalogMap(ctx context.Context, acc *model.Account) (map[string]string, error) {
	rt, err := d.runtimeFor(acc)
	if err != nil {
		return nil, err
	}
	if err := d.ensureFreshSession(ctx, rt); err != nil {
		return nil, qoderError(err)
	}
	rt.mu.Lock()
	sess := rt.sess
	rt.mu.Unlock()
	if sess == nil {
		return nil, fmt.Errorf("no session")
	}
	raw, err := d.fetchModelCatalog(ctx, rt.realm, sess)
	if err != nil {
		return nil, qoderError(err)
	}
	cat := extractCatalog(raw)
	if cat == nil {
		return nil, fmt.Errorf("live catalogue is empty")
	}
	out := map[string]string{}
	for k, v := range cat.ModelMap {
		out[k] = v
	}
	return out, nil
}

// QuotaRaw fetches the raw quota document (diagnostics / future panel detail).
//
// BP-324: this used to be a SECOND copy of the quota fetch with the pre-fix
// logic (COSY session token), so the panel's 刷新额度 and the diagnostics
// probes kept answering 401 TOKEN_EXPIRE on intl while probe_all (fetchUsageDoc)
// was fixed. The two implementations are now one: fetchUsageDoc owns the
// per-realm host and token choice.
func (d *Driver) QuotaRaw(ctx context.Context, acc *model.Account) (map[string]any, error) {
	rt, err := d.runtimeFor(acc)
	if err != nil {
		return nil, err
	}
	doc, err := d.fetchUsageDoc(ctx, rt)
	if err != nil {
		return nil, qoderError(err)
	}
	return doc, nil
}

// Probe implements driver.Prober via the OpenAPI quota endpoint.
func (d *Driver) Probe(ctx context.Context, acc *model.Account) (*driver.ProbeResult, error) {
	rt, err := d.runtimeFor(acc)
	if err != nil {
		return nil, uperr.New(uperr.ClassAuth, 0, "qoder: %v", err)
	}
	doc, err := d.fetchUsageDoc(ctx, rt)
	if err != nil {
		if ue, ok := uperr.As(err); ok {
			return nil, ue
		}
		return nil, qoderError(err)
	}
	return probeCreditsFromDoc(doc), nil
}

// fetchUsageDoc pulls the quota document (probe + BP-304 recast share it).
//
// BP-324 (2026-11-14), two stacked defects found and fixed:
//  1. the HOST was realm-blind — d.openAPIBase() is the CN-constant domain, so
//     an intl probe carried its intl-issued token to the CN host, which
//     answers 401 TOKEN_EXPIRE "token is not active" for a token it never
//     issued (hourly probe_all failures since BP-305 onboarding);
//  2. the intl host's endpoint is proven (live, openapi.qoder.sh) to accept
//     the jobToken-exchange bearer (jt-) the check-in path uses — 200 with the
//     full document — so intl authenticates with that bearer directly. CN
//     keeps the COSY session token, which has always worked there; a 401 on
//     any realm falls back to the bearer once before giving up.
func (d *Driver) fetchUsageDoc(ctx context.Context, rt *runtime) (map[string]any, error) {
	var tok string
	if rt.realm.Name == "intl" {
		// BP-324: intl quota needs NO COSY session at all (PAT → jt- → quota,
		// measured live). Skipping ensureFreshSession keeps the probe off the
		// flaky api3 bootstrap entirely; the chat path bootstraps on its own
		// when a session is actually needed.
		t, err := d.openBearer(ctx, rt)
		if err != nil {
			log.Printf("qoder: intl quota bearer exchange failed: %v", err)
			return nil, err
		}
		tok = t
	} else {
		if err := d.ensureFreshSession(ctx, rt); err != nil {
			log.Printf("qoder: quota session bootstrap failed (realm=%s): %v", rt.realm.Name, err)
			return nil, err
		}
		rt.mu.Lock()
		tok = rt.securityOauth
		rt.mu.Unlock()
		if tok == "" {
			t, err := d.openBearer(ctx, rt)
			if err != nil {
				return nil, err
			}
			tok = t
		}
	}
	doc, err := d.quotaDocFor(ctx, rt, tok)
	if err != nil {
		if ue, ok := uperr.As(err); ok && ue.Status == http.StatusUnauthorized {
			// The session token lapsed (CN) or the bearer expired mid-flight:
			// one bearer retry before giving up.
			log.Printf("qoder: quota GET 401 (realm=%s), retrying with the exchange bearer", rt.realm.Name)
			t, berr := d.openBearer(ctx, rt)
			if berr != nil {
				return nil, err
			}
			doc, err = d.quotaDocFor(ctx, rt, t)
		}
	}
	return doc, err
}

// quotaDocFor performs one authenticated GET of the quota document. The host
// is the runtime's REALM host (BP-305): the old call used d.openAPIBase() —
// the CN-constant domain — so intl probes carried an intl-issued token to the
// CN host, which answers 401 TOKEN_EXPIRE "token is not active" for a token
// it never issued. This was the last remaining d.* base call site.
func (d *Driver) quotaDocFor(ctx context.Context, rt *runtime, tok string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.openAPIBase()+quotaPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := d.rpc.Do(req)
	if err != nil {
		return nil, uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "qoder: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, classifyQoder(resp.StatusCode, string(raw))
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, uperr.New(uperr.ClassTransport, 0, "qoder: quota decode: %v", err)
	}
	return doc, nil
}

// probeCreditsFromDoc maps the quota document onto the balance: plan remain/
// total, addon + org + dedicated packages as Bonus (BP-98 Qoder-7b — the
// dedicatedResourcePackages array used to be dropped, so an account with a
// dedicated pack read as poorer than it is; magpie 0.2.30 parseUsage adds
// every package under "Dedicated credits").
func probeCreditsFromDoc(doc map[string]any) *driver.ProbeResult {
	remain := toInt64(doc["plan_remaining"])
	total := toInt64(doc["plan_total"])
	addon := toInt64(doc["addon_remaining"])
	addonTotal := int64(0)
	note := fmt.Sprintf("plan %d/%d, addon %d, org %d", toInt64(doc["plan_used"]), total,
		addon, toInt64(doc["org_remaining"]))
	// Live documents nest the numbers under userQuota (usageType=credits).
	if uq, ok := doc["userQuota"].(map[string]any); ok {
		remain = toInt64(uq["remaining"])
		total = toInt64(uq["total"])
		note = fmt.Sprintf("%s %d/%d %s (used %d)", toString(doc["userType"]),
			remain, total, toString(uq["unit"]), toInt64(uq["used"]))
		if aq, ok := doc["addOnQuota"].(map[string]any); ok {
			addon = toInt64(aq["remaining"])
			addonTotal = toInt64(aq["total"])
		}
	}
	bonus := addon
	bonusTotal := addonTotal
	if oq, ok := doc["orgResourcePackage"].(map[string]any); ok {
		if avail, _ := oq["available"].(bool); avail {
			bonus += toInt64(oq["remaining"])
			bonusTotal += toInt64(oq["total"])
		}
	}
	dedicated := int64(0)
	dedicatedTotal := int64(0)
	if pkgs, ok := doc["dedicatedResourcePackages"].([]any); ok {
		for _, it := range pkgs {
			if pkg, ok := it.(map[string]any); ok {
				dedicated += toInt64(pkg["remaining"])
				dedicatedTotal += toInt64(pkg["total"])
			}
		}
	}
	if dedicated > 0 {
		bonus += dedicated
		bonusTotal += dedicatedTotal
		note += fmt.Sprintf(", dedicated %d", dedicated)
	}
	// BP-290 (qhub #141): the INTL plan's SOTA-dedicated pool is its own
	// bucket, not part of plan/add-on. The key drifted across quota endpoint
	// generations (sotaCredits / sota / sotaQuota / sotaSpecial), the value
	// itself as a bare number or a {remaining,total} map; the first key
	// PRESENT wins (present-and-0 is a real "pool exhausted", absent means
	// the account has no such pool — CN accounts never do).
	sota, sotaTotal := int64(0), int64(0)
	for _, key := range []string{"sotaCredits", "sota", "sotaQuota", "sotaSpecial"} {
		v, ok := doc[key]
		if !ok {
			continue
		}
		if m, ok := v.(map[string]any); ok {
			sota, sotaTotal = toInt64(m["remaining"]), toInt64(m["total"])
		} else {
			sota = toInt64(v)
		}
		break
	}
	if sota != 0 || sotaTotal != 0 {
		note += fmt.Sprintf(", sota %d", sota)
	}
	return &driver.ProbeResult{Credits: &model.Credits{
		Remain: remain, Total: total, Bonus: bonus, BonusTotal: bonusTotal,
		Sota: sota, SotaTotal: sotaTotal, UpdatedAt: time.Now(),
	}, Note: note}
}

// LoginPAT validates a personal access token and builds the account
// (panel onboarding). The stable identity is the jobToken id.
func (d *Driver) LoginPAT(ctx context.Context, pat, label, realm string) (*model.Account, error) {
	pat = strings.TrimSpace(pat)
	if !strings.HasPrefix(pat, "pt-") {
		return nil, fmt.Errorf("PAT 必须以 pt- 开头")
	}
	// The PAT's own identity seeds the device: onboarding the same PAT twice
	// yields the same virtual device instead of a fresh random one.
	m := deriveMachineIDs(patFingerprint(pat), d.machineSalt())
	c := &Creds{PAT: pat, Name: label, MachineID: m.machineID, MachineToken: m.machineToken, MachineType: m.machineType}
	jt, err := d.exchangeJobToken(ctx, d.realmCfgFor(realm), c)
	if err != nil {
		return nil, err
	}
	id := toString(jt["id"])
	name := toString(jt["name"])
	if id == "" {
		return nil, fmt.Errorf("jobToken 响应缺少 id，无法建立稳定身份")
	}
	return &model.Account{
		ID: model.ChannelQoder + ":" + id, Channel: model.ChannelQoder, Realm: normalizeRealm(realm),
		UID: id, Nickname: firstNonEmpty(label, name, "qoder"),
		CredsJSON: c.Marshal(),
	}, nil
}

// --- helpers ---

// quotaCodes are the codes Qoder's own client counts as a plan's usage or
// credits used up (magpie-community/plugins packages/qoder 0.2.30
// QUOTA_CODES, read from the app's qoder-agent-sdk worker): a 429-class
// exhaustion — without this split they landed in bad_request and the pool
// kept hammering an empty account instead of cooling it to the daily reset.
var quotaCodes = map[string]bool{
	"110": true, "112": true, "113": true, "114": true, "115": true,
	"116": true, "117": true, "118": true, "119": true, "122": true,
}

// requestCodes refuse THIS request, not the account: sensitive content, not
// supported, input too long, too many media, a custom model's service
// (magpie 0.2.30 REQUEST_CODES). bad_request stays right for these.
var requestCodes = map[string]bool{
	"406": true, "416": true, "430": true, "80411": true, "80412": true,
	"100400": true, "100401": true, "100403": true,
}

// upstreamFailedRe is Qoder saying the model's own vendor behind it failed:
// "Error in upstream response", which Qoder sends as a 400 (magpie 0.2.30
// UPSTREAM_FAILED, SlouchyQuill507 on Discord). Nothing is wrong with the
// request or the account — it is a transport failure the pool may retry
// elsewhere, not a bad request that ends the turn as the client's fault.
var upstreamFailedRe = regexp.MustCompile(`(?i)\berror in upstream response\b`)

// qoderBodyCode extracts the top-level business code from a Qoder body
// (number or digit string).
func qoderBodyCode(body string) string {
	var env struct {
		Code any `json:"code"`
	}
	if json.Unmarshal([]byte(body), &env) != nil {
		return ""
	}
	switch t := env.Code.(type) {
	case float64:
		return fmt.Sprint(int(t))
	case string:
		return t
	}
	return ""
}

// qoderNestedDoc unwraps the 403 envelope's nested message JSON (a raw object
// or a JSON-escaped string) and returns the fields both nested-refusal
// classifiers read. Shared by qoderNestedPermission and qoderNestedCallCount.
// queueRefusesService (BP-362, qoder2api-hub c3bb164d01's single-variable
// A/B) reports whether a 10605 queue signal is the disguised refusal:
// serviceAvailable:false with an explicit queueCount 0. The A/B held every
// variable but a literal brand sentence and this exact shape never released —
// waiting out the queue budget only holds the client's connection. Absent
// fields do not refuse: only the observed refusal shape does.
func queueRefusesService(body string) bool {
	inner := extractJSONObject(body)
	// Two shapes reach the classifier: the chat envelope whose message field
	// IS the nested doc (string-wrapped or not), and the bare nested doc.
	var env struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal([]byte(inner), &env) == nil && len(env.Message) > 0 {
		inner = string(env.Message)
		if trimmed := strings.TrimSpace(inner); strings.HasPrefix(trimmed, `"`) {
			var s string
			if json.Unmarshal([]byte(trimmed), &s) == nil {
				inner = s
			}
		}
	}
	var doc struct {
		ServiceAvailable *bool `json:"serviceAvailable"`
		QueueCount       *int  `json:"queueCount"`
	}
	if json.Unmarshal([]byte(inner), &doc) != nil {
		return false
	}
	return doc.ServiceAvailable != nil && !*doc.ServiceAvailable &&
		doc.QueueCount != nil && *doc.QueueCount == 0
}

func qoderNestedDoc(body string) (subCode string, isQueued, serviceAvailable bool, retryAfter any, ok bool) {
	var env struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal([]byte(body), &env) != nil || len(env.Message) == 0 {
		return "", false, false, nil, false
	}
	inner := env.Message
	if len(inner) > 0 && inner[0] == '"' {
		var s string
		if json.Unmarshal(inner, &s) != nil {
			return "", false, false, nil, false
		}
		inner = []byte(s)
	}
	var doc struct {
		IsQueued          bool   `json:"isQueued"`
		ServiceAvailable  bool   `json:"serviceAvailable"`
		RetryAfterSeconds any    `json:"retryAfterSeconds"`
		SubCode           string `json:"subCode"`
	}
	if json.Unmarshal(inner, &doc) != nil {
		return "", false, false, nil, false
	}
	return doc.SubCode, doc.IsQueued, doc.ServiceAvailable, doc.RetryAfterSeconds, true
}

// qoderNestedPermission reports Qoder's nested RESOURCE_LIMIT refusal: the
// HTTP 403's message field is itself a JSON document (Zhengyuuuui/qoder2api
// internal/bridge/errors.go), and when the inner doc says the account is NOT
// queued, has NO retryAfterSeconds, and carries subCode RESOURCE_LIMIT, the
// account simply has no entitlement for this model. The old path matched the
// "10605" substring first (ClassSoftRate, account-wide) or fell to 403→Auth
// (token refresh + account rest) — both wrong for a per-model permission wall.
func qoderNestedPermission(body string) bool {
	subCode, isQueued, serviceAvailable, retryAfter, ok := qoderNestedDoc(body)
	if !ok || subCode != "RESOURCE_LIMIT" || isQueued || serviceAvailable {
		return false
	}
	switch n := retryAfter.(type) {
	case nil:
	case float64:
		if n > 0 {
			return false
		}
	case string:
		if n != "" && n != "0" {
			return false
		}
	}
	return true
}

// qoderNestedCallCount reports Qoder's nested CALL_COUNT_LIMIT refusal — the
// tool-call-quota wall on the same nested envelope as RESOURCE_LIMIT
// (BP-223; Zhengyuuuui/qoder2api 8d49aa6e: their escaped-quote match missed
// it and the verdict fell to a credential kill; our JSON parse reads the doc,
// the gap was the classification). Queued or carrying a positive
// retryAfterSeconds it is a wait-and-repoll signal; otherwise the quota is
// spent for the window — a per-model hold, never ClassAuth.
func qoderNestedCallCount(body string) (queued bool, ok bool) {
	subCode, isQueued, _, retryAfter, hasDoc := qoderNestedDoc(body)
	if !hasDoc || subCode != callCountCode {
		return false, false
	}
	switch n := retryAfter.(type) {
	case float64:
		if n > 0 {
			return true, true
		}
	case string:
		if v, err := strconv.ParseFloat(n, 64); err == nil && v > 0 {
			return true, true
		}
	}
	return isQueued, true
}

// qoderQuotaFallback recovers the quota codes 110/112 when the body hides
// them: the HTTP 403's message field can carry the code inside a nested or
// escaped JSON document, or state it as prose with no parseable code at all
// (qoder2api-hub #108: `pricingUrl` / `"code":"112"` for the drained credit
// pool, `Billing daily count exceeded` / `"code":"110"` for the daily
// billing cap). Without this the walls fell through to the generic 403 →
// ClassAuth, which pauses the account as if the token were bad and fires a
// pointless refresh.
func qoderQuotaFallback(body string) string {
	// 2026-12-16 scan (plugins 266bf864, #2332): an international
	// personal_ultra account with credits left but the day's allowance spent
	// gets HTTP 403/401 "Daily allowance exhausted. Confirm to continue at
	// 0.8 times the normal model price using credits." (also "User quota
	// exhausted"). That is a plan quota, not a lapsed sign-in: keep the login,
	// no refresh, 429 with the daily reset. Qoder's own code "105" is a
	// lapsed sign-in even when the same prose rides along, so it wins.
	if qoderBodyCode(body) == "105" || strings.Contains(body, `"code":"105"`) {
		return ""
	}
	lower := strings.ToLower(body)
	if strings.Contains(body, `"code":"110"`) || strings.Contains(lower, "billing daily count exceeded") ||
		strings.Contains(lower, "daily allowance exhausted") || strings.Contains(lower, "user quota exhausted") {
		return "110"
	}
	if strings.Contains(body, `"code":"112"`) || strings.Contains(body, "pricingUrl") {
		return "112"
	}
	return ""
}

// nextLocal04 is the house daily-reset boundary (pool.NextDay4AM): the next
// 04:00 local. The Qoder daily billing counter clears at local midnight, so
// this is a conservative overnight rest.
func nextLocal04(now time.Time) time.Time {
	n := now.AddDate(0, 0, 1)
	return time.Date(n.Year(), n.Month(), n.Day(), 4, 0, 0, 0, now.Location())
}

// disabledModelRe (BP-304): the shape Qoder answers for a model the
// account's listing has turned off — `400 unknown or disabled model "key"`.
var disabledModelRe = regexp.MustCompile(`unknown or disabled model "([^"]+)"`)

// nextLocal10 is the next daily-credits grant. Qoder releases the day's
// share at 10:00 local (BP-150/151), so a credits-exhausted rest ends there.
func nextLocal10(now time.Time) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, now.Location())
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

// recastCreditsOffModel (BP-304, plugins qoder 0.2.64 #880, magpie#5726):
// once the daily credits are spent, Qoder turns the account's models OFF in
// the listing and answers chat requests with `400 unknown or disabled model`
// — which reads as a bad request while the truth is "this account's quota is
// gone until the 10:00 grant". The recast fires only when ALL THREE hold:
// the error names that shape, the LIVE listing has the key marked disabled
// (a fresh fetch — the 10-minute cache can predate the drain), and the
// account's usage says nothing spendable is left. An id the upstream never
// served, credits still remaining, or an unreadable usage doc all stay a 400
// (misakano's own boundary: 宁可少判不可判错).
func (d *Driver) recastCreditsOffModel(ctx context.Context, rt *runtime, ue *uperr.Error) *uperr.Error {
	if ue == nil || ue.Class != uperr.ClassBadRequest {
		return ue
	}
	m := disabledModelRe.FindStringSubmatch(ue.Message)
	if m == nil {
		return ue
	}
	key := m[1]
	rt.mu.Lock()
	sess := rt.sess
	rt.mu.Unlock()
	if sess == nil {
		return ue
	}
	raw, err := d.fetchModelCatalog(ctx, rt.realm, sess)
	if err != nil {
		return ue
	}
	cat := extractCatalog(raw)
	off := cat != nil && cat.Off[key]
	doc, docErr := d.fetchUsageDoc(ctx, rt)
	var cr *model.Credits
	if docErr == nil {
		cr = probeCreditsFromDoc(doc).Credits
	}
	return recastCreditsOff(ue, key, off, cr)
}

// recastCreditsOff is the BP-304 decision, split out for the branch matrix:
// recast ONLY when the key is confirmed disabled in the live listing AND the
// usage doc says nothing is spendable. Every other combination keeps the
// original 400.
func recastCreditsOff(ue *uperr.Error, key string, off bool, cr *model.Credits) *uperr.Error {
	if key == "" || !off {
		return ue
	}
	if cr == nil || cr.Remain+cr.Bonus+cr.Sota > 0 {
		return ue
	}
	e := uperr.New(uperr.ClassHardCredit, 429,
		"qoder: usage limit reached (credits exhausted): %s is off in the account's listing until the daily grant", key)
	e.Code = "credits_off"
	e.ResetAt = nextLocal10(time.Now())
	return e
}

func classifyQoder(status int, body string) *uperr.Error {
	text := clip(body, 300)
	if qoderNestedPermission(body) {
		// Per-model entitlement wall: hold the model (the pool fills in the
		// request's model), leave the account live for everything else, and
		// re-probe in an hour.
		e := uperr.New(uperr.ClassModelRate, 403, "qoder: model not available on this account (RESOURCE_LIMIT): %s", text)
		e.ResetAt = time.Now().Add(time.Hour)
		return e
	}
	if queued, ok := qoderNestedCallCount(body); ok {
		// BP-223: the tool-call-quota wall. Queued → the wait-and-repoll
		// family of 10605 (the message carries the marker so the Stream loop
		// engages the queue machinery); spent → a per-model hold like
		// RESOURCE_LIMIT. Never the credential verdict.
		if queued {
			return uperr.New(uperr.ClassSoftRate, 403, "qoder: tool call quota queued (CALL_COUNT_LIMIT): %s", text)
		}
		e := uperr.New(uperr.ClassModelRate, 403, "qoder: tool call quota exhausted (CALL_COUNT_LIMIT): %s", text)
		e.ResetAt = time.Now().Add(time.Hour)
		return e
	}
	if strings.Contains(body, busyCode) || status == http.StatusTooManyRequests {
		// BP-362: the 10605-carrying body may be the disguised refusal rather
		// than a queue — fail it request-scoped instead of engaging the wait.
		if strings.Contains(body, busyCode) && queueRefusesService(body) {
			return uperr.New(uperr.ClassBadRequest, status,
				"qoder: upstream refused this request with a serviceAvailable:false queue envelope (queueCount 0): %s", text)
		}
		return uperr.New(uperr.ClassSoftRate, status, "qoder: %s", text)
	}
	// The business code inside the body decides before the HTTP status does.
	code := qoderBodyCode(body)
	if !quotaCodes[code] {
		// Only replace with the fallback when it actually found a quota code;
		// the old unconditional assignment erased every non-quota business
		// code (406 included) before requestCodes could see it (BP-375).
		if fb := qoderQuotaFallback(body); fb != "" {
			code = fb
		}
	}
	switch {
	case quotaCodes[code]:
		e := uperr.New(uperr.ClassHardCredit, 429, "qoder: usage limit reached (%s): %s", code, text)
		e.Code = code
		// BP-152: the usage counters behind 110/112 are account-level (one
		// plan's daily count / credit pool, qoder2api-hub #108), not a
		// per-model allowance. The explicit ResetAt tells the pool to keep
		// the whole account resting until then instead of folding this into
		// a 60-second model hold, after which the drained account would be
		// picked again and hit the same wall every minute.
		switch code {
		case "110":
			e.ResetAt = nextLocal04(time.Now())
		case "112":
			e.ResetAt = time.Now().Add(30 * time.Minute)
		}
		return e
	case upstreamFailedRe.MatchString(body):
		e := uperr.New(uperr.ClassTransport, 502, "qoder: upstream vendor failed: %s", text)
		if code != "" {
			e.Code = code
		}
		return e
	case requestCodes[code]:
		if code == "406" {
			// Qoder's 406 is a content-safety refusal (Qwen Code reads the
			// same backend as content filtered). It is request-level: never
			// rest the account; let the gateway surface the content-policy
			// wording and try a sibling/channel.
			e := uperr.New(uperr.ClassContentBlocked, 400, "qoder: content policy refused (406): %s", text)
			e.Code = code
			return e
		}
		e := uperr.New(uperr.ClassBadRequest, 400, "qoder: refused the request (%s): %s", code, text)
		e.Code = code
		return e
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return uperr.New(uperr.ClassAuth, status, "qoder: %s", text)
	case status == 406:
		e := uperr.New(uperr.ClassContentBlocked, 400, "qoder: content policy refused (406): %s", text)
		e.Code = "406"
		return e
	case status >= 500:
		return uperr.New(uperr.ClassTransport, status, "qoder: %s", text)
	case status >= 400:
		return uperr.New(uperr.ClassBadRequest, status, "qoder: %s", text)
	default:
		return uperr.New(uperr.ClassInternal, status, "qoder: %s", text)
	}
}

// qoderError maps a non-uperr transport/context error into a class.
func qoderError(err error) error {
	if err == nil {
		return nil
	}
	var ue *uperr.Error
	if errors.As(err, &ue) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return uperr.New(uperr.ClassCanceled, 0, "qoder: %v", err)
	}
	return uperr.New(uperr.ClassTransport, 0, "qoder: %v", err)
}

func isDoneLine(line string) bool {
	if !strings.HasPrefix(line, "data:") {
		return false
	}
	payload := strings.TrimSpace(line[5:])
	if payload == "[DONE]" {
		return true
	}
	var env struct {
		Body string `json:"body"`
	}
	if json.Unmarshal([]byte(payload), &env) == nil && env.Body == "[DONE]" {
		return true
	}
	return false
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// machineIDs is one derived virtual device (2026-10-21; qoder2api-hub /
// Zhengyuuuui Go port parity). The formulas are byte-identical to the
// reference's qoder_fingerprint.py for the same seed:
//
//	machineID     md5("machine:{seed}")              → 32 hex
//	machineType   md5("machinetype:{seed}")[:18]     → 18 hex
//	machineToken  sha512("machinetoken:{seed}")[:43] → 43 base64url
//
// Deriving from the account UID (+ an optional install salt) instead of
// minting random UUIDs gives one stable virtual device per account — the
// upstream never sees machine-code drift across re-logins — and unrelated
// accounts never share a device. Changing the salt changes every fingerprint
// at once, which is equivalent to moving the whole install to a new machine:
// generate it once, then never change it.
type machineIDs struct {
	machineID    string
	machineToken string
	machineType  string
}

func deriveMachineIDs(uid, salt string) machineIDs {
	if uid == "" {
		panic("qoder: deriveMachineIDs requires a non-empty seed (uid)")
	}
	seed := uid
	if salt != "" {
		seed = seed + "|salt:" + salt
	}
	id := md5Hex("machine:" + seed)
	typ := md5Hex("machinetype:" + seed)[:18]
	sum := sha512.Sum512([]byte("machinetoken:" + seed))
	tok := base64.RawURLEncoding.EncodeToString(sum[:])[:43]
	return machineIDs{machineID: id, machineToken: tok, machineType: typ}
}

// machineSalt returns this install's device-fingerprint salt, persisted under
// the data directory so it survives restarts. It must be generated once and
// then never change: editing it rotates every account's virtual device, which
// upstream reads as "the same user suddenly appeared on a new machine".
//
// A fresh random salt per process would be worse than useless — every restart
// would mint new device credentials for accounts that need them regenerated,
// so the salt is written to disk on first use. Empty dir (tests, library use)
// falls back to a stable in-process constant.
func (d *Driver) machineSalt() string {
	d.saltOnce.Do(func() {
		if d.cfg.DataDir == "" {
			d.saltVal = "qoder-default-salt"
			return
		}
		path := filepath.Join(d.cfg.DataDir, "qoder-device-salt")
		if raw, err := os.ReadFile(path); err == nil {
			if s := strings.TrimSpace(string(raw)); s != "" {
				d.saltVal = s
				return
			}
		}
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			d.saltVal = "qoder-fallback-salt"
			return
		}
		s := hex.EncodeToString(b)
		if err := os.WriteFile(path, []byte(s+"\n"), 0o600); err != nil {
			log.Printf("qoder: could not persist device salt (%v); using in-memory value", err)
		}
		d.saltVal = s
	})
	return d.saltVal
}

// patFingerprint derives the seed for a PAT-based onboarding: the same PAT
// always maps to the same virtual device, without storing the PAT itself in
// the seed.
func patFingerprint(pat string) string {
	sum := sha512.Sum512([]byte("pat:" + strings.TrimSpace(pat)))
	return hex.EncodeToString(sum[:])[:32]
}

func newMachineIDs() (id, token, typ string) {
	return newUUID(), newUUID() + newUUID(), newUUID()[:18]
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func marshalCompact(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return truncateRunes(string(raw), 160)
}

// randIntN returns a pseudo-random int in [0,n) for queue-wait jitter. The
// jitter desynchronises clients that were queued on the same model, so they do
// not wake up and stampede the queue together.
func randIntN(n int) int {
	if n <= 0 {
		return 0
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	v := int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	if v < 0 {
		v = -v
	}
	return v % n
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
