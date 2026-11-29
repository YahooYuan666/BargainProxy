// Package antigravity implements the Google Cloud Code Assist channel
// (Antigravity reverse proxy). Protocol notes follow the clean-room behaviour
// spec recorded in research/2026-10-13-三项目与生态调研.md: v1internal
// generateContent wrapper, loadCodeAssist project discovery, quota window
// buckets, QuotaFailure reset parsing, force-stream aggregation.
package antigravity

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bargainproxy/internal/config"
	"bargainproxy/internal/driver"
	"bargainproxy/internal/driver/streamx"
	"bargainproxy/internal/httpx"
	"bargainproxy/internal/ir"
	"bargainproxy/internal/model"
	"bargainproxy/internal/uperr"
)

const (
	// refreshSkew refreshes credentials this far before expiry (50 minutes).
	refreshSkew = 50 * time.Minute
	// maxSSELine guards against unbounded SSE lines.
	maxSSELine = 8 << 20
	// skipThoughtSignature is Google's documented placeholder for model-turn
	// functionCall parts whose original thought_signature was not preserved.
	// Gemini 3 thinking models stamp every functionCall part with a signature
	// and reject replayed tool-call history without one (HTTP 400 "Function
	// call is missing a thought_signature in functionCall parts"). OpenAI /
	// Anthropic-protocol clients cannot round-trip the Gemini-internal
	// signature, so the replayed part carries this sentinel instead —
	// AIClient2API OpenAIConverter.GEMINI_OPENAI_THOUGHT_SIGNATURE parity
	// (用户实测 2026-10-16：gemini-3.8-flash-high + 工具调用复现 400)。
	skipThoughtSignature = "skip_thought_signature_validator"
)

// Creds is the on-disk credential shape for an antigravity account.
type Creds struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
	ProjectID    string    `json:"project_id,omitempty"`
	Email        string    `json:"email,omitempty"`
}

// Driver implements driver.Driver for the antigravity channel.
type Driver struct {
	cfg  config.AntigravitySettings
	http *http.Client // streaming chat calls (no total timeout + header/idle watchdogs)
	rpc  *http.Client // short refresh / quota / project calls (total timeout)

	// Experimental real-thought-signature replay (BP-44): capture upstream
	// signatures and attach them when the tool-call history is replayed.
	// Off by default; toggled from the panel settings page.
	sigCache  *thoughtSigCache
	sigReplay atomic.Bool

	// BP-340: per-account model catalog (id → upstream model enum), the
	// credential-specific identifier the Gemini 4 band gates on.
	catalogOnce sync.Once
	catalog     *modelCatalogs
}

// New builds the driver. httpClient may be nil (default client).
func New(cfg config.AntigravitySettings, httpClient *http.Client) *Driver {
	if httpClient == nil {
		httpClient = httpx.ChatClient() // streaming: no total timeout, header watchdog
	}
	// BP-332: the RPC lane (quota / project / refresh probes) rides the h1
	// no-ALPN transport, matching the native Antigravity client's wire shape
	// (CLIProxyAPI d0c90bb5 + issue #7671: one credential must not present two
	// TLS fingerprints to Google). BP-331 wired this WITHOUT the explicit
	// NextProtos=nil and every quota probe broke with "malformed HTTP
	// response … http2_handshake_failed"; with that line in place the same
	// probes answer HTTP/1.1 (controlled A/B, 4/4 rounds). The CHAT lane stays
	// on the default transport for now — upstream changed only the discovery
	// path, and moving chat is a separate decision after this proves out.
	return &Driver{cfg: cfg, http: httpClient, rpc: httpx.RPCClientH1(), sigCache: newThoughtSigCache()}
}

// SetThoughtSignatureReplay toggles the experimental real-signature replay
// (panel hot setting; gateway asserts this method). Off = the BP-42
// placeholder path, unchanged.
func (d *Driver) SetThoughtSignatureReplay(enabled bool) { d.sigReplay.Store(enabled) }

// sigLookup builds the replay resolver passed to buildRequest: non-nil only
// while the experimental toggle is on (nil keeps the placeholder path). The
// returned flag reports whether any cached signature was actually attached —
// Stream uses it to self-heal a stale-signature rejection. The account is part
// of the cache key: signatures are account-bound upstream (sub2api field
// evidence), so a rotated account must miss rather than replay a doomed one.
func (d *Driver) sigLookup(upstreamModel, accountID string) (func(callID, name string) (string, bool), *bool) {
	used := new(bool)
	if !d.sigReplay.Load() {
		return nil, used
	}
	return func(callID, name string) (string, bool) {
		sig, ok := d.sigCache.get(accountID, upstreamModel, callID, name)
		if ok {
			*used = true
		}
		return sig, ok
	}, used
}

// Channel implements driver.Driver.
func (d *Driver) Channel() string { return model.ChannelAntigravity }

// ParseCreds decodes the account credential blob.
func ParseCreds(raw []byte) (*Creds, error) {
	var c Creds
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("antigravity: parse creds: %w", err)
	}
	return &c, nil
}

// Refresh implements driver.Refresher: exchanges the refresh token for a new
// access token and updates the credential blob in place.
func (d *Driver) Refresh(ctx context.Context, acc *model.Account) error {
	creds, err := ParseCreds(acc.CredsJSON)
	if err != nil {
		return err
	}
	if creds.RefreshToken == "" {
		return uperr.New(uperr.ClassAuth, 401, "antigravity: no refresh_token")
	}
	// Explicit config values win; otherwise fall back to Google's public CLI
	// client (same fallback the panel onboarding uses) so probe/refresh work
	// out of the box without config.json OAuth entries.
	clientID, clientSecret := d.cfg.GoogleOAuthClientID, d.cfg.GoogleOAuthClientSecret
	if clientID == "" || clientSecret == "" {
		clientID, clientSecret = config.GoogleOAuthFallback()
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {creds.RefreshToken},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.rpc.Do(req)
	if err != nil {
		return uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "antigravity refresh: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		class := uperr.ClassAuth
		if resp.StatusCode >= 500 {
			class = uperr.ClassTransport
		}
		return uperr.New(class, resp.StatusCode, "antigravity refresh: %s", truncate(body, 300))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return uperr.New(uperr.ClassAuth, 0, "antigravity refresh: bad token response")
	}
	creds.AccessToken = tok.AccessToken
	if tok.ExpiresIn > 0 {
		creds.Expiry = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	} else {
		creds.Expiry = time.Now().Add(time.Hour)
	}
	updated, err := json.Marshal(creds)
	if err != nil {
		return err
	}
	acc.CredsJSON = updated
	acc.CredsDirty = true
	return nil
}

// ensureFresh refreshes when the access token is about to expire.
func (d *Driver) ensureFresh(ctx context.Context, acc *model.Account) (*Creds, error) {
	creds, err := ParseCreds(acc.CredsJSON)
	if err != nil {
		return nil, uperr.New(uperr.ClassAuth, 0, "%v", err)
	}
	if creds.AccessToken != "" && time.Until(creds.Expiry) > refreshSkew {
		return creds, nil
	}
	if err := d.Refresh(ctx, acc); err != nil {
		if ue, ok := uperr.As(err); ok && ue.Class == uperr.ClassTransport && creds.AccessToken != "" && time.Now().Before(creds.Expiry) {
			return creds, nil // still valid, keep going
		}
		return nil, err
	}
	return ParseCreds(acc.CredsJSON)
}

// Stream implements driver.Driver.
// resolveCreds returns fresh credentials and the effective project id for a
// request, discovering the project on first use. Shared by the chat and image
// paths; a discovery failure is not fatal (some upstream builds accept
// requests without a project).
func (d *Driver) resolveCreds(ctx context.Context, acc *model.Account) (*Creds, string, error) {
	creds, err := d.ensureFresh(ctx, acc)
	if err != nil {
		return nil, "", err
	}
	project := creds.ProjectID
	if project == "" {
		project = acc.ProjectID
	}
	if project == "" {
		if pid, perr := d.loadCodeAssist(ctx, acc.ID, creds.AccessToken); perr == nil && pid != "" {
			project = pid
			creds.ProjectID = pid
			if b, merr := json.Marshal(creds); merr == nil {
				acc.CredsJSON = b
				acc.CredsDirty = true
			}
			// BP-314: mirror it onto the account record as well. The creds blob
			// and Account.ProjectID are two separate homes for the same fact:
			// the driver reads the blob, while the panel and the accounts table's
			// project_id column read the record. Writing only the blob left the
			// column empty for every account (field 2026-11-12: all three read
			// project_id=""), so the panel could not show which project an
			// account was actually using, and a fresh process had to rediscover
			// it on the first request.
			acc.ProjectID = pid
		}
	}
	return creds, project, nil
}

func (d *Driver) Stream(ctx context.Context, call driver.ChatCall, emit driver.Emit) (*ir.ChatResponse, error) {
	acc := call.Account
	creds, project, err := d.resolveCreds(ctx, acc)
	if err != nil {
		return nil, err
	}

	lookup, sigUsed := d.sigLookup(call.UpstreamModel, acc.ID)
	body, err := buildRequestWithEnvelope(project, call.UpstreamModel, call.Request, lookup, d.envelopeFor(ctx, acc, creds.AccessToken, call.UpstreamModel))
	if err != nil {
		return nil, uperr.New(uperr.ClassBadRequest, 400, "antigravity: build payload: %v", err)
	}

	resp, err := d.doStream(ctx, creds.AccessToken, call.UpstreamModel, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		// Keep the upstream error body in the server log: the classifier only
		// forwards a truncated message to the client, and clients (AI SDKs)
		// routinely swallow the detail — diagnosing a 400 then needs guessing
		// (user report 2026-10-16 14:11: two 400s with no server-side trace).
		log.Printf("antigravity: upstream error status=%d model=%s account=%s body=%s",
			resp.StatusCode, call.UpstreamModel, acc.ID, truncate(raw, 500))
		// Optional: write the request we actually sent beside the answer, so a
		// generic upstream rejection ("Request contains an invalid argument",
		// which names no field) can be diffed against a hand-built request that
		// answers 200. Off unless channels.antigravity.dump_dir is set.
		d.dumpFailure(acc.ID, call.UpstreamModel, resp.StatusCode, body, raw)
		ue := classifyHTTP(resp.StatusCode, raw, call.UpstreamModel)
		httpx.ApplyRetryAfter(ue, resp.Header)
		// BP-335 (CLIProxyAPI ec25cc83): a 401/403 means this credential is
		// flagged. Any keep-alive socket opened with it is suspect — the next
		// account sharing this transport would reuse it and fail immediately.
		// Dropping the idle pool costs one TLS handshake on the next request
		// and removes a class of "the second account fails too" reports.
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if tr, ok := d.http.Transport.(*http.Transport); ok && tr != nil {
				tr.CloseIdleConnections()
			}
		}
		// Experimental replay (BP-44) can go stale — the account switched, the
		// model changed, or the upstream expired the signature. The experiment
		// must never make things worse than the placeholder path: on a
		// thought_signature rejection retry once with the placeholder.
		if !(*sigUsed && ue.Class == uperr.ClassBadRequest && strings.Contains(ue.Message, "thought_signature")) {
			return nil, ue
		}
		log.Printf("antigravity: replayed thought_signature rejected by upstream; retrying with placeholder")
		body, err = buildRequestWithEnvelope(project, call.UpstreamModel, call.Request, nil, d.envelopeFor(ctx, acc, creds.AccessToken, call.UpstreamModel))
		if err != nil {
			return nil, ue
		}
		resp, err = d.doStream(ctx, creds.AccessToken, call.UpstreamModel, body)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			ue := classifyHTTP(resp.StatusCode, raw, call.UpstreamModel)
			httpx.ApplyRetryAfter(ue, resp.Header)
			return nil, ue
		}
	}
	body2 := httpx.WatchIdle(resp.Body, httpx.IdleTimeout())
	defer body2.Close()

	// Diagnosis aid (BP-115): with channels.antigravity.dump_ok set, also keep
	// the requests that WORKED, so a failing body can be diffed against a
	// passing one. Without this the dump only ever shows failures, and the
	// difference — the whole question — stays invisible.
	if d.cfg.DumpOK && d.cfg.DumpDir != "" {
		d.dumpFailure(acc.ID, call.UpstreamModel, resp.StatusCode, body, []byte("(200; stream not captured)"))
	}
	return d.parseSSE(ctx, body2, call, emit)
}

// doStream posts to the v1internal endpoint. Host order matches the
// AIClient2API reference (baseURLs[0] = daily): the daily host serves chat
// from a separate quota pool — pinned to prod, exhausted accounts 429 even
// while daily still has headroom (observed live 2026-10-15).
func (d *Driver) doStream(ctx context.Context, token, upstreamModel string, body []byte) (*http.Response, error) {
	ua := uaForModel(upstreamModel)
	hosts := []string{d.cfg.BaseURL}
	if d.cfg.DailyURL != "" && d.cfg.DailyURL != d.cfg.BaseURL {
		hosts = append([]string{d.cfg.DailyURL}, hosts...) // daily first, prod fallback
	}
	u := fmt.Sprintf("%s/v1internal:streamGenerateContent?alt=sse", strings.TrimRight(hosts[0], "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "text/event-stream")
	// BP-256: bound ONE host's wait for response headers, so a HANGING primary
	// falls through to the fallback instead of eating the whole request.
	//
	// Field 2026-11-01: gemini "你好" hung for minutes and the log showed
	// `daily-cloudcode-pa… : http2: timeout awaiting response headers` only
	// after 6m40s. The failover below triggers on transport errors and 5xx — a
	// hang is neither, so the fallback host (which answers 429 immediately) was
	// never consulted. Meanwhile the hung request held one of antigravity's
	// three in-flight slots for its whole life, so a few of them made the
	// channel look completely dead.
	//
	// hostDeadline is deliberately generous: measured real first-byte times on
	// this channel reach 224s for 76k-token prompts, so this is a hang cutter,
	// not a latency budget. 0 disables it.
	hostDeadline := d.cfg.HostDeadline.D()
	//
	// BP-258: this deadline covers the wait for response HEADERS only, and it
	// must NOT outlive this function. The body of a streaming response is read
	// by the CALLER (parseSSE), and canceling the request context kills that
	// read. The first cut of BP-256 used `context.WithTimeout` + `defer
	// cancelHost()`, so the cancel fired the instant doStream returned — i.e.
	// the instant headers arrived — and every stream died 1-4s in with
	// "context canceled" (field 2026-11-01 02:57: three antigravity legs,
	// status=0, class=transport, while the client was still connected). The
	// faster the host answered headers, the faster the stream died, which is
	// why it looked like a Gemini/Claude regression rather than a driver bug.
	//
	// So: WithCancel + a timer we STOP once headers are in, and the cancel is
	// handed to the body so the context lives exactly as long as the stream.
	hostCtx := ctx
	var cancelHost context.CancelFunc
	var stopWaitTimer func() bool
	if hostDeadline > 0 {
		hostCtx, cancelHost = context.WithCancel(ctx)
		stopWaitTimer = time.AfterFunc(hostDeadline, cancelHost).Stop
	}
	req = req.WithContext(hostCtx)
	resp, err := d.http.Do(req)
	if stopWaitTimer != nil {
		stopWaitTimer() // headers are here (or the attempt is already over)
	}
	if err != nil {
		if cancelHost != nil {
			cancelHost()
		}
		// The fallback below uses the PARENT ctx on purpose: a primary that ran
		// out of ITS deadline is a hang, and reusing the expired host context
		// would make the fallback fail instantly — which is exactly how a
		// hanging daily host looked like a dead channel.
		// Transport error on the primary host: try the fallback host once.
		if len(hosts) > 1 {
			u2 := fmt.Sprintf("%s/v1internal:streamGenerateContent?alt=sse", strings.TrimRight(hosts[1], "/"))
			req2, rerr := http.NewRequestWithContext(ctx, http.MethodPost, u2, bytes.NewReader(body))
			if rerr == nil {
				req2.Header = req.Header.Clone()
				if resp2, err2 := d.http.Do(req2); err2 == nil {
					return resp2, nil
				}
			}
		}
		return nil, uperr.New(httpx.ClassifyTransportErr(ctx, err), 0, "antigravity: %v", err)
	}
	// BP-259: a 429 on one host does NOT mean the account is out of quota.
	//
	// The daily and prod hosts keep SEPARATE quota ledgers — measured
	// 2026-11-01 03:10 with one 180KB / 45k-token body against all three
	// accounts: daily answered 200 in 2.5s/3.4s/19.7s while prod answered 429
	// RESOURCE_EXHAUSTED in 0.7-0.9s for the SAME token and body. The old code
	// only failed over on transport errors and 5xx, so a 429 on the primary
	// ended the request even though the other host had headroom. That is
	// exactly the reported shape: the Antigravity IDE answers in seconds while
	// the gateway reports "upstream rate limited".
	if (resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests) && len(hosts) > 1 {
		// BP-314: a MODEL_CAPACITY_EXHAUSTED 503 must NOT fall through to the
		// other host. That verdict is about Google's fleet for one model and is
		// identical on both hosts; the prod host's ledger, however, has been
		// drained for months (measured 2026-11-01 and again 2026-11-12: prod
		// answers 429 RESOURCE_EXHAUSTED in ~300ms while daily answers 200 in
		// ~1.1s), so retrying there replaces the honest "no capacity" with a
		// misleading "quota exhausted" — which is how 2026-11-12's incident read
		// as "no credits left" while five_hour was at 100%.
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if cancelHost != nil {
			cancelHost()
		}
		if isCapacityExhausted(strings.ToLower(string(raw))) {
			return &http.Response{
				StatusCode: resp.StatusCode,
				Body:       io.NopCloser(bytes.NewReader(raw)),
				Header:     http.Header{},
			}, nil
		}
		// Server-side failure or quota wall on the primary: retry once on the
		// fallback host.
		u2 := fmt.Sprintf("%s/v1internal:streamGenerateContent?alt=sse", strings.TrimRight(hosts[1], "/"))
		req2, rerr := http.NewRequestWithContext(ctx, http.MethodPost, u2, bytes.NewReader(body))
		if rerr == nil {
			req2.Header.Set("Content-Type", "application/json")
			req2.Header.Set("Authorization", "Bearer "+token)
			req2.Header.Set("User-Agent", ua)
			req2.Header.Set("Accept", "text/event-stream")
			if resp2, err2 := d.http.Do(req2); err2 == nil {
				// The fallback answered. A 2xx is a real answer; anything else
				// is still an error, but it must not mask a 429 from the
				// primary with an unrelated fallback failure — report whichever
				// says more (a 429 stays a 429 so the model-scoped cooldown is
				// applied to the right bucket).
				if resp2.StatusCode < 300 {
					return resp2, nil
				}
				if resp2.StatusCode != http.StatusTooManyRequests {
					resp2.Body.Close()
					// Keep the primary's diagnosis: it is the host that was
					// actually asked first.
					return &http.Response{
						StatusCode: resp.StatusCode,
						Body:       io.NopCloser(bytes.NewReader(raw)),
						Header:     http.Header{},
					}, nil
				}
				return resp2, nil
			}
		}
		// Fallback also failed: report the primary status.
		resp2 := &http.Response{
			StatusCode: resp.StatusCode,
			Body:       io.NopCloser(bytes.NewReader(raw)),
			Header:     http.Header{},
		}
		return resp2, nil
	}
	if cancelHost != nil {
		// The stream context must live exactly as long as the body: hand the
		// cancel to the reader so the timer's context is released when the
		// caller finishes (or drops) the stream, not before.
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancelHost}
	}
	return resp, nil
}

// cancelOnClose releases the per-host wait context when the stream ends.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// parseSSE consumes the Gemini SSE stream, emitting IR events and building
// the aggregated response.
func (d *Driver) parseSSE(ctx context.Context, r io.Reader, call driver.ChatCall, emit driver.Emit) (*ir.ChatResponse, error) {
	sc := streamx.NewSplitScanner(r) // BP-318: 粘帧 data 行在行级拆成多次 Scan
	sc.Buffer(make([]byte, 0, 64*1024), maxSSELine)

	out := &ir.ChatResponse{
		Model:     call.Request.Model,
		CreatedAt: time.Now().Unix(),
		Message:   ir.Message{Role: ir.RoleAssistant},
	}
	var (
		textBuf    strings.Builder
		thinkBuf   strings.Builder
		toolCalls  []ir.ToolCall
		usage      ir.Usage
		stop       ir.StopReason
		gotUsage   bool
		terminated bool
		lastSig    string // newest thought_signature seen in this turn (BP-44)
	)

	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, uperr.New(uperr.ClassCanceled, 0, "antigravity: stream canceled: %v", err)
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		// BP-180: a bare "[DONE]" without the "data:" prefix terminates too.
		if line == "[DONE]" {
			terminated = true
			break
		}
		if !strings.HasPrefix(line, "data:") {
			// BP-335 (CLIProxyAPI ec25cc83): a 200 response whose body is a
			// plain JSON document rather than an SSE stream. Some builds answer
			// errors this way, and the line used to be skipped as "not a data:
			// frame" — the turn then ended with no terminal signal at best, or
			// as a clean empty success at worst, and the quota/refusal error
			// inside the body never reached the classifier.
			if strings.HasPrefix(line, "{") {
				if fe := detectFrameError(line, call.UpstreamModel); fe != nil {
					return nil, fe
				}
			}
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			terminated = true
			break
		}
		// Mid-stream error frame on a 200 stream (ticket 36): Gemini opens the
		// stream and can then report quota/overload/safety errors as a frame;
		// ignoring it counted the request as success (no penalty, sticky
		// stayed). Classify via the HTTP classifier with a derived status.
		if fe := detectFrameError(payload, call.UpstreamModel); fe != nil {
			return nil, fe
		}
		var frame struct {
			Response geminiResponse `json:"response"`
			// Some builds return the response unwrapped.
			Candidates []struct {
				Content      geminiContent `json:"content"`
				FinishReason string        `json:"finishReason"`
			} `json:"candidates"`
			UsageMetadata *geminiUsage `json:"usageMetadata"`
			// BP-291 (CLIProxyAPI be69162): some antigravity builds carry the
			// usage under cpaUsageMetadata instead of usageMetadata — read it
			// as a fallback so those frames don't book as "no usage reported".
			CpaUsageMetadata *geminiUsage    `json:"cpaUsageMetadata"`
			PromptFeedback   *promptFeedback `json:"promptFeedback"`
		}
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			continue // tolerate unknown frames
		}
		gr := frame.Response
		if len(gr.Candidates) == 0 && len(frame.Candidates) > 0 {
			gr.Candidates = nil // unwrapped form handled below
			for _, c := range frame.Candidates {
				gr.Candidates = append(gr.Candidates, geminiCandidate{Content: c.Content, FinishReason: c.FinishReason})
			}
			gr.UsageMetadata = frame.UsageMetadata
			if frame.PromptFeedback != nil {
				gr.PromptFeedback = frame.PromptFeedback
			}
		}
		// BP-291: usageMetadata absent → the cpaUsageMetadata shape is the
		// same evidence from builds that rename it (wrapped form first, then
		// the unwrapped top level).
		if gr.UsageMetadata == nil {
			gr.UsageMetadata = gr.CpaUsageMetadata
		}
		if gr.UsageMetadata == nil && frame.CpaUsageMetadata != nil {
			gr.UsageMetadata = frame.CpaUsageMetadata
		}
		// BP-155: a safety block arrives as promptFeedback.blockReason with NO
		// candidates and NO error object. The old path read the clean stream
		// end as "no terminal signal" (transport) and cross-account-retried a
		// request no account could answer. No account penalty, no rotation.
		if pf := gr.PromptFeedback; pf != nil && pf.BlockReason != "" &&
			!strings.EqualFold(pf.BlockReason, "BLOCK_REASON_UNSPECIFIED") {
			return nil, uperr.New(uperr.ClassContentBlocked, 400,
				"antigravity: prompt blocked by safety filter (%s): %s", pf.BlockReason, pf.BlockReasonMessage)
		}
		for _, cand := range gr.Candidates {
			for _, part := range cand.Content.Parts {
				// Track the newest signature in this turn: Gemini usually puts
				// it on the functionCall part itself, but a leading thought /
				// text part may carry it for the calls that follow (BP-44).
				if part.ThoughtSignature != "" {
					lastSig = part.ThoughtSignature
				}
				switch {
				case part.Text != "" && part.Thought:
					thinkBuf.WriteString(part.Text)
					if err := emit(ir.StreamEvent{Kind: ir.EvThinking, Delta: part.Text}); err != nil {
						return nil, err
					}
				case part.Text != "":
					textBuf.WriteString(part.Text)
					// BP-331 (magpie 2ba62f7f + c5f2a67d): the quota system
					// sometimes answers as a MODEL TURN — a 200 stream whose
					// whole text is the rejection ("Individual quota reached …
					// Resets in 1h18m40s"). Left alone it reads as a normal
					// answer, the model never rests, and every later request
					// re-pays the prefill to hear it again. Checked while the
					// text is still short; the offending delta is withheld.
					if qerr := bodyQuotaReject(textBuf.String(), call.UpstreamModel); qerr != nil {
						return nil, qerr
					}
					if err := emit(ir.StreamEvent{Kind: ir.EvText, Delta: part.Text}); err != nil {
						return nil, err
					}
				case part.FunctionCall != nil:
					args, _ := json.Marshal(part.FunctionCall.Args)
					tc := ir.ToolCall{
						ID:        fmt.Sprintf("call_%d_%s", len(toolCalls), randHex(4)),
						Name:      part.FunctionCall.Name,
						Arguments: string(args),
					}
					toolCalls = append(toolCalls, tc)
					// Capture the real signature for the experimental replay
					// cache (BP-44). The call id we mint here is exactly what
					// the client echoes back next turn, so it is the join key.
					if sig := part.ThoughtSignature; sig != "" || lastSig != "" {
						if sig == "" {
							sig = lastSig
						}
						if d.sigReplay.Load() {
							d.sigCache.put(call.Account.ID, call.UpstreamModel, tc.ID, tc.Name, sig)
							log.Printf("antigravity: thought-signature replay: captured signature for call %s (model=%s, account=%s, %d chars)",
								tc.ID, call.UpstreamModel, call.Account.ID, len(sig))
						}
					}
					if err := emit(ir.StreamEvent{Kind: ir.EvToolStart, ToolIndex: len(toolCalls) - 1, ToolCall: &ir.ToolCall{ID: tc.ID, Name: tc.Name}}); err != nil {
						return nil, err
					}
					if err := emit(ir.StreamEvent{Kind: ir.EvToolArgs, ToolIndex: len(toolCalls) - 1, Delta: tc.Arguments}); err != nil {
						return nil, err
					}
				}
			}
			if cand.FinishReason != "" {
				terminated = true
				// BP-154: MALFORMED_FUNCTION_CALL is an upstream sampling
				// glitch, not a valid end — mapping it to STOP used to hand
				// the client an empty 200 success with no retry chance
				// (sub2api #8362). Only while nothing has reached the client;
				// once frames flowed, ending cleanly is the least-bad exit.
				if strings.EqualFold(cand.FinishReason, "MALFORMED_FUNCTION_CALL") &&
					textBuf.Len() == 0 && thinkBuf.Len() == 0 && len(toolCalls) == 0 {
					return nil, uperr.New(uperr.ClassTransport, 200,
						"antigravity: upstream returned a malformed function call (finishReason=MALFORMED_FUNCTION_CALL)")
				}
				stop = mapFinish(cand.FinishReason)
			}
		}
		if gr.UsageMetadata != nil {
			u := gr.UsageMetadata
			usage = ir.Usage{
				InputTokens:     u.PromptTokenCount,
				OutputTokens:    u.CandidatesTokenCount,
				ReasoningTokens: u.ThoughtsTokenCount,
			}
			if u.CachedContentTokenCount != nil {
				usage.CachedInputTokens = *u.CachedContentTokenCount
				usage.CacheKnown = true
			}
			gotUsage = true
		}
	}
	if err := sc.Err(); err != nil {
		if httpx.IdleFired(r) {
			return nil, uperr.New(uperr.ClassUpstreamTimeout, 0,
				"antigravity: stream stalled (no data for %s)", httpx.IdleTimeout())
		}
		if ctx.Err() != nil {
			return nil, uperr.New(uperr.ClassCanceled, 0, "antigravity: stream canceled: %v", ctx.Err())
		}
		return nil, uperr.New(uperr.ClassTransport, 0, "antigravity: stream read: %v", err)
	}

	if ctx.Err() != nil {
		return nil, uperr.New(uperr.ClassCanceled, 0, "antigravity: stream canceled: %v", ctx.Err())
	}
	if !terminated {
		return nil, uperr.New(uperr.ClassTransport, 0, "antigravity: stream ended without terminal signal")
	}
	// BP-335 empty reply (CLIProxyAPI 892fc486): the stream can terminate
	// CLEANLY ([DONE]) having emitted no text, no reasoning and no tool call.
	// Before this guard that shape returned a success-shaped response, the
	// gateway booked it as a healthy answer, and the client saw a 200 with an
	// empty body. ClassTransport is the right verdict here (the gateway has its
	// own empty-reply net at the exit, but catching it at the driver names the
	// channel and lets the pool's normal failover run).
	if textBuf.Len() == 0 && thinkBuf.Len() == 0 && len(toolCalls) == 0 {
		return nil, uperr.New(uperr.ClassEmptyReply, 0,
			"antigravity: stream ended cleanly with no content (no text, no reasoning, no tool call)")
	}
	// BP-298: the loop broke on [DONE] — read the tail so the pooled
	// connection survives.
	httpx.Drain(r)

	if len(toolCalls) > 0 && (stop == "" || stop == ir.StopEnd) {
		// Gemini reports finishReason STOP even when it emitted function
		// calls; from the client's perspective this turn ends in tool use.
		stop = ir.StopToolUse
	}
	if stop == "" {
		stop = ir.StopEnd
	}
	out.Message.Content = []ir.ContentPart{{Kind: "text", Text: textBuf.String()}}
	out.Thinking = thinkBuf.String()
	out.Message.ToolCalls = toolCalls
	out.StopReason = stop
	out.Usage = usage
	if gotUsage {
		if err := emit(ir.StreamEvent{Kind: ir.EvUsage, Usage: &usage}); err != nil {
			return nil, err
		}
	}
	if err := emit(ir.StreamEvent{Kind: ir.EvDone, Stop: stop}); err != nil {
		return nil, err
	}
	return out, nil
}

// loadCodeAssist discovers the Cloud AI Companion project id. The project id
// feeds request construction, so a truncated read is an error, not a miss.
//
// BP-314: this request MUST carry the CLI User-Agent. Without it the upstream
// answers 200 with an EMPTY cloudaicompanionProject (silently — no error, no
// message), so project discovery "succeeded" with "" and every chat request
// went out with no project at all. Measured 2026-11-12 20:5x, same token, same
// host, one variable:
//
//	no UA  → cloudaicompanionProject: ""      (all 3 accounts, both hosts)
//	with UA → cloudaicompanionProject: "aicode-consumers"
//
// AIClient2API does not hit this because its callApi sets the UA on EVERY
// request uniformly (getAntigravityRequestUserAgent). We had the UA on chat and
// on the quota probe but not here, which is why the DB project_id column was
// empty for all three accounts and the request dump showed no project field.
func (d *Driver) loadCodeAssist(ctx context.Context, accID, token string) (string, error) {
	u := strings.TrimRight(d.cfg.BaseURL, "/") + "/v1internal:loadCodeAssist"
	// AIClient2API sends {"metadata":{"ideType":"ANTIGRAVITY"}}; we sent
	// {"pluginType":"GEMINI"} (copied from the Code Assist CLI path). Both
	// shapes are accepted, but the IDE identity is the one the reference uses
	// for this channel, so match it (BP-314).
	body := []byte(`{"metadata":{"ideType":"ANTIGRAVITY"}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", antigravityUA)
	resp, err := d.rpc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		log.Printf("antigravity: loadCodeAssist read failed (account=%s): %v", accID, err)
		return "", fmt.Errorf("loadCodeAssist: read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("loadCodeAssist: %s", truncate(raw, 200))
	}
	var out struct {
		CloudAICompanionProject string `json:"cloudaicompanionProject"`
		Project                 string `json:"project"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.CloudAICompanionProject != "" {
		return out.CloudAICompanionProject, nil
	}
	return out.Project, nil
}

// Probe implements driver.Prober: refresh credentials and fetch quota windows
// via retrieveUserQuotaSummary (best effort).
func (d *Driver) Probe(ctx context.Context, acc *model.Account) (*driver.ProbeResult, error) {
	creds, err := d.ensureFresh(ctx, acc)
	if err != nil {
		return nil, err
	}
	res := &driver.ProbeResult{Note: "credentials refreshed"}
	windows, err := d.fetchQuota(ctx, acc.ID, creds.AccessToken)
	if err != nil {
		log.Printf("antigravity: probe quota fetch failed (account=%s): %v", acc.ID, err)
		res.Note += "; quota fetch failed: " + err.Error()
	} else if len(windows) > 0 {
		res.Windows = windows
		res.Note = "credentials + quota windows refreshed"
	} else {
		res.Note += "; quota returned no windows"
	}
	return res, nil
}

// fetchQuota reads quota summary buckets. The upstream serves the summary
// from the DAILY host first (AIClient2API parity: getQuotaSummary pins
// daily-cloudcode-pa); the prod host is tried as fallback. Windows feed pool
// scoring, so a truncated read must surface as an error rather than an empty
// window map (ticket 11).
func (d *Driver) fetchQuota(ctx context.Context, accID, token string) (map[string]model.Window, error) {
	hosts := []string{d.cfg.BaseURL}
	if d.cfg.DailyURL != "" && d.cfg.DailyURL != d.cfg.BaseURL {
		hosts = append([]string{d.cfg.DailyURL}, hosts...) // daily first
	}
	var lastErr error
	for _, host := range hosts {
		windows, err := d.fetchQuotaHost(ctx, host, token)
		if err == nil {
			return windows, nil
		}
		lastErr = err
		log.Printf("antigravity: quota probe failed on %s (account=%s): %v", host, accID, err)
	}
	return nil, lastErr
}

// antigravityUA is the CLI identity the Antigravity endpoints expect. A bare
// or generic User-Agent gets 429-limited on chat and 403 on quota (both
// observed live); the reference clients always send the full CLI string.
const antigravityUA = "antigravity/2.8.1 windows/amd64"

// argonCLIUA is the identity the Argon band requires (BP-162): requests for
// gemini-4-argon-* must come from the CLI fingerprint, not the IDE one.
const argonCLIUA = "antigravity/cli/1.4.2 darwin/arm64"

// minClaudeThinkingBudget (BP-372, CLIProxyAPI b11aacdd2b) is the smallest
// thinking budget Claude's backend accepts; anything squeezed below it means
// the caller asked for thinking they cannot have, and the whole
// thinkingConfig is dropped rather than sent invalid.
const minClaudeThinkingBudget = 1024

// antigravityHubUA is the hub-family identity (BP-338): the upstream gates
// Gemini 4 models to clients at or above version 2.23.0 (CLIProxyAPI
// antigravity_version.go), and our 2.8.1 chat identity gets a bare 404
// NOT_FOUND for every gemini-4-* id while the SAME account answers claude-*
// with 200 in the same second (live 2026-11-25 04:09/06:01). The first hub
// attempt ("antigravity/hub/2.29.0 windows/amd64", bare) ALSO 404ed — the
// real format from CLIProxyAPI's AntigravityUserAgent() is
//
//	antigravity/hub/<ver> (aidev_client; os_type=<os>; arch=<arch>; cl=<changelist>)
//
// version+cl pairs come from their mapped table (2.34.0 → cl=1026637980,
// the current fallback release); the parenthesized metadata is required.
const antigravityHubUA = "antigravity/hub/2.34.0 (aidev_client; os_type=windows; arch=amd64; cl=1026637980)"

// uaForModel picks the request identity for a model.
func uaForModel(upstreamModel string) string {
	name := upstreamModelName(upstreamModel)
	if strings.HasPrefix(name, "gemini-4-argon") {
		return argonCLIUA
	}
	// BP-338: the Gemini 4 band sits behind a client-version gate; the old
	// chat identity is rejected with 404 before tier is even considered.
	if strings.HasPrefix(name, "gemini-4-") {
		return antigravityHubUA
	}
	return antigravityUA
}

func (d *Driver) fetchQuotaHost(ctx context.Context, host, token string) (map[string]model.Window, error) {
	u := strings.TrimRight(host, "/") + "/v1internal:retrieveUserQuotaSummary"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	// The quota endpoint rejects generic UAs with 403: it expects the CLI
	// identity (3r-waterline parity: "antigravity/<ver> <os>/<arch>").
	req.Header.Set("User-Agent", antigravityUA)
	resp, err := d.rpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("quota: status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		log.Printf("antigravity: quota probe read failed (account host=%s): %v", host, err)
		return nil, fmt.Errorf("quota: read body: %w", err)
	}
	return ParseQuotaWindows(raw)
}

// ParseQuotaWindows extracts 5h/weekly windows from a quota summary body.
// Tolerant to the observed bucket shapes: groups[].buckets[] with bucketId
// containing "gemini" or "claude"/"3p" and "5h"/"weekly", plus
// remainingFraction / resetTime. Each account carries TWO ledgers — Gemini
// (gemini-*) and Claude/3p (claude-*) — each with a 5-hour and a weekly
// window (3r-waterline domain model). Keys: five_hour/weekly (Gemini ledger)
// and claude_five_hour/claude_weekly (Claude ledger).
func ParseQuotaWindows(raw []byte) (map[string]model.Window, error) {
	var doc struct {
		Groups []struct {
			Buckets []struct {
				BucketID          string  `json:"bucketId"`
				RemainingFraction float64 `json:"remainingFraction"`
				ResetTime         string  `json:"resetTime"`
			} `json:"buckets"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	now := time.Now()
	out := map[string]model.Window{}
	for _, g := range doc.Groups {
		for _, b := range g.Buckets {
			id := strings.ToLower(b.BucketID)
			isGemini := strings.Contains(id, "gemini")
			isClaude := strings.Contains(id, "claude") || strings.Contains(id, "3p")
			if !isGemini && !isClaude {
				continue
			}
			reset, err := time.Parse(time.RFC3339, b.ResetTime)
			if err != nil {
				continue
			}
			fr := b.RemainingFraction
			if fr < 0 {
				fr = 0
			}
			if fr > 1 {
				fr = 1
			}
			var key string
			switch {
			case strings.Contains(id, "5h") || strings.Contains(id, "5-hour"):
				if isClaude {
					key = "claude_five_hour"
				} else {
					key = "five_hour"
				}
			case strings.Contains(id, "weekly") || strings.Contains(id, "week"):
				if isClaude {
					key = "claude_weekly"
				} else {
					key = "weekly"
				}
			}
			if key == "" {
				continue
			}
			out[key] = model.Window{RemainingFraction: fr, ResetAt: reset, UpdatedAt: now}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("quota: no gemini/claude windows found")
	}
	return out, nil
}

// Models returns a static best-effort model list; the canonical catalog is
// configured in config.Models and the panel resolves discovery per account.
func (d *Driver) Models(ctx context.Context) ([]string, error) {
	return []string{
		"gemini-pro-agent",
		"gemini-3.1-pro-preview",
		"gemini-3-pro-high",
		"gemini-3-pro-low",
		"gemini-3.5-flash-high",
		"gemini-3.5-flash-low",
	}, nil
}

// --- payload building ---

type geminiPart struct {
	Text         string          `json:"text,omitempty"`
	Thought      bool            `json:"thought,omitempty"`
	InlineData   *geminiBlob     `json:"inlineData,omitempty"`
	FunctionCall *geminiFnCall   `json:"functionCall,omitempty"`
	FunctionResp *geminiFnResult `json:"functionResponse,omitempty"`
	// ThoughtSignature: Gemini 3 thinking models stamp functionCall parts with
	// a signature and REQUIRE it back when the tool-call history is replayed.
	// OpenAI-protocol clients cannot round-trip it, so replayed calls carry
	// Google's documented placeholder (see skipThoughtSignature).
	ThoughtSignature string `json:"thoughtSignature,omitempty"`
}

type geminiBlob struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFnCall struct {
	// ID is Antigravity's PRIVATE extension on functionCall parts (not part of
	// the public Gemini API). Google's backend translates these Gemini-shaped
	// contents into Anthropic messages for Claude models and fills
	// tool_use.id from it; a missing id fails that translation with 400
	// "messages.N.content.M.tool_use.id: Field required" (BP-114, field
	// 2026-10-25 18:49 — the first claude-model turns with a tool history all
	// died there). The reference carries the same field and synthesizes ids
	// for clients that cannot know about it.
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type geminiFnResult struct {
	// ID must pair the functionCall it answers (see geminiFnCall.ID).
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
	// Parts (BP-273): tool results can carry images (browser screenshots);
	// the vendor reads them from inlineData parts nested INSIDE the
	// functionResponse (CLIProxyAPI be86430518). Empty for text-only results.
	Parts []geminiPart `json:"parts,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiCandidate struct {
	Content      geminiContent `json:"content"`
	FinishReason string        `json:"finishReason"`
}

type geminiUsage struct {
	PromptTokenCount     int `json:"promptTokenCount"`
	CandidatesTokenCount int `json:"candidatesTokenCount"`
	TotalTokenCount      int `json:"totalTokenCount"`
	// Pointer: the upstream omits the field when no prefix cache was involved,
	// and "absent" must not read as a reported zero (BP-53 hit-rate sample).
	CachedContentTokenCount *int `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int  `json:"thoughtsTokenCount"`
}

type geminiResponse struct {
	Candidates       []geminiCandidate `json:"candidates"`
	UsageMetadata    *geminiUsage      `json:"usageMetadata"`
	CpaUsageMetadata *geminiUsage      `json:"cpaUsageMetadata"` // BP-291 fallback shape
	PromptFeedback   *promptFeedback   `json:"promptFeedback"`
}

// promptFeedback is Google's pre-candidate safety verdict (BP-155).
type promptFeedback struct {
	BlockReason        string `json:"blockReason"`
	BlockReasonMessage string `json:"blockReasonMessage"`
}

type v1InternalRequest struct {
	Project     string          `json:"project,omitempty"`
	Model       string          `json:"model"`
	RequestType string          `json:"requestType"`
	UserAgent   string          `json:"userAgent"`
	RequestID   string          `json:"requestId"`
	Request     json.RawMessage `json:"request"`
}

// ensureAntigravityToolIDs backfills the private id field on functionCall /
// functionResponse parts (BP-114). Google's Gemini→Anthropic translation for
// Claude models requires both: tool_use.id comes from functionCall.id and
// tool_result.tool_use_id from functionResponse.id; either missing fails the
// whole request with 400 "messages.N.content.M.tool_use.id: Field required".
//
// Call ids come from the client history and are present in the normal flow;
// the pass exists for histories that lost them (repaired pairings, foreign
// replays). A call without an id gets a synthetic one; a result without an id
// is paired to the most recent unanswered call OF THE SAME NAME (FIFO) — the
// same closed-form strategy the reference uses, no cross-request state.
// continueTurnText is what a user turn put after a trailing model turn
// says: go on from there (gcp-ai 0.2.1's CONTINUE_TEXT).
const continueTurnText = "Continue."

// leadingModelTurnText opens the user turn a leading model turn needs
// (gcp-ai 0.2.1's LEADING_USER_TEXT).
const leadingModelTurnText = "[Continuing from previous AI thoughts...]"

// hardenGeminiContents reshapes the outbound conversation into the history
// shapes Gemini/Vertex accepts (BP-289, plugins gcp-ai 5112465 #734):
//
//  1. a user turn holding both a functionResponse and the user's own parts
//     is split — responses first, the user's parts in a user turn of their
//     own after them;
//  2. a conversation OPENING with the model's turn gets a user turn before
//     it;
//  3. a conversation ENDING with the model's turn gets a user turn after
//     it (the compaction-prompt sniffing upstream also does is magpie's own
//     compact flow; a plain "Continue." serves every case here).
//
// Order matters: the split runs first so the leading/trailing checks read
// the turns that actually go out. A conversation that already fits the
// rules is returned byte-identical.
func hardenGeminiContents(contents []geminiContent) []geminiContent {
	if len(contents) == 0 {
		return contents
	}
	out := make([]geminiContent, 0, len(contents)+2)
	for _, turn := range contents {
		if turn.Role != "user" || len(turn.Parts) < 2 {
			out = append(out, turn)
			continue
		}
		var resp, own []geminiPart
		for _, p := range turn.Parts {
			if p.FunctionResp != nil {
				resp = append(resp, p)
			} else {
				own = append(own, p)
			}
		}
		if len(resp) > 0 && len(own) > 0 {
			out = append(out, geminiContent{Role: "user", Parts: resp})
			out = append(out, geminiContent{Role: "user", Parts: own})
			continue
		}
		out = append(out, turn)
	}
	if out[0].Role == "model" {
		out = append([]geminiContent{{Role: "user", Parts: []geminiPart{{Text: leadingModelTurnText}}}}, out...)
	}
	if out[len(out)-1].Role == "model" {
		out = append(out, geminiContent{Role: "user", Parts: []geminiPart{{Text: continueTurnText}}})
	}
	return out
}

func ensureAntigravityToolIDs(contents []geminiContent) {
	// Pass 1: every call carries an id (synthetic when the history lost it).
	for ci := range contents {
		for pi := range contents[ci].Parts {
			if fc := contents[ci].Parts[pi].FunctionCall; fc != nil && fc.ID == "" {
				fc.ID = "toolu_vrtx_" + randHex(24)
			}
		}
	}
	// Pass 2: collect each name's call ids in wire order, then hand them out
	// FIFO to that name's id-less results. Parallel calls of one name pair in
	// appearance order — the only ordering information the wire carries.
	queue := map[string][]string{}
	for ci := range contents {
		for pi := range contents[ci].Parts {
			if fc := contents[ci].Parts[pi].FunctionCall; fc != nil && fc.Name != "" {
				queue[fc.Name] = append(queue[fc.Name], fc.ID)
			}
		}
	}
	for ci := range contents {
		for pi := range contents[ci].Parts {
			fr := contents[ci].Parts[pi].FunctionResp
			if fr == nil || fr.ID != "" || fr.Name == "" {
				continue
			}
			if ids := queue[fr.Name]; len(ids) > 0 {
				fr.ID = ids[0]
				queue[fr.Name] = ids[1:]
			}
		}
	}
}

// upstreamModelName translates a routed model id into the name the Antigravity
// upstream actually serves (BP-113).
// Field evidence 2026-10-25 17:17: the routes carried `gemini-claude-sonnet-4-6`
// — a CLIENT display name borrowed from the reference project — straight onto
// the wire. The upstream answered daily 404 "Requested entity was not found"
// and prod 429 RESOURCE_EXHAUSTED for that name, while the SAME account, the
// SAME payload and the bare name `claude-sonnet-4-6` answered 200 on the daily
// host (probed across all three accounts). The accounts were never dead and
// the quota never exhausted (the IDE shows 97% remaining): only the name was
// wrong, and the two error shapes were both lies about it.
//
// The reference resolves client display names to upstream ids before sending
// (resolveAntigravityUpstreamModel: gemini-claude-* → claude-*); this driver
// never had that layer, and it worked from 10-16 to 10-24 only because the
// daily host tolerated unknown names until Google tightened it.
func upstreamModelName(model string) string {
	if after, ok := strings.CutPrefix(model, "gemini-claude-"); ok {
		return "claude-" + after
	}
	// BP-162: the Argon band only answers through the CLI/App client and is
	// served as "-medium" upstream (AIClient2API e272a83); the IDE client
	// never sees it.
	if strings.HasPrefix(model, "gemini-4-argon") {
		return "gemini-4-argon-medium"
	}
	return model
}

// maxToolResultImages bounds how many tool-result images one request may carry
// on this egress. The number matches AIClient2API's #718 budget (BP-70) because
// this driver is where that budget came from: the reference implementation is
// ClaudeConverter, whose tool images become Gemini inlineData — the same shape
// written here. Images are expensive and a single tool round can return many;
// keeping the most recent ones still gives the model the latest screenshots.
const maxToolResultImages = 5

// toolImageOmitted is what the model reads where an over-budget image used to
// be. AIClient2API uses the same wording ("[Earlier image omitted: too many
// images in one request. Re-read the file if you need to see it again.]") and
// the phrasing is the point: it says both that a picture existed and that the
// model may re-fetch it, which is what stops the "I think I looked, but the
// conclusion keeps shifting" loop (BP-315).
const toolImageOmitted = "[Earlier image omitted: too many images in one request. Re-read the file if you need to see it again.]"

// planToolImageBudget marks which tool-result images fall outside the budget.
// Walks the history backwards so the MOST RECENT max images survive, and keys
// the answer by {message index, image index within that message} — the caller
// walks forward and needs to know per-image, not per-message, because one
// result can carry several.
func planToolImageBudget(msgs []ir.Message, max int) map[[2]int]bool {
	dropped := map[[2]int]bool{}
	if max <= 0 {
		return dropped
	}
	kept := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != ir.RoleTool {
			continue
		}
		imgIdx := 0
		for _, p := range msgs[i].Content {
			if p.Kind != "image" || p.ImageB64 == "" {
				continue
			}
			if kept >= max {
				dropped[[2]int{i, imgIdx}] = true
			} else {
				kept++
			}
			imgIdx++
		}
	}
	return dropped
}

// buildRequest assembles the v1internal payload. replay (may be nil) resolves
// a real thought_signature for a replayed tool call — nil or a miss falls back
// to the documented placeholder (BP-42/BP-44).
// buildRequest keeps the historical 4-argument shape for tests and callers that
// do not need the agent envelope; buildRequestWithEnvelope is the live path.
// sepDouble joins the system blocks the way a client would have sent them:
// one blank line between messages.
const sepDouble = "\n\n"

func buildRequest(project, upstreamModel string, req *ir.ChatRequest, replay func(callID, name string) (string, bool)) ([]byte, error) {
	return buildRequestWithEnvelope(project, upstreamModel, req, replay, nil)
}

func buildRequestWithEnvelope(project, upstreamModel string, req *ir.ChatRequest, replay func(callID, name string) (string, bool), env *requestEnvelope) ([]byte, error) {
	upstreamModel = upstreamModelName(upstreamModel)
	var (
		contents   []geminiContent
		sysParts   []geminiPart
		tools      []map[string]any
		genConfig  = map[string]any{}
		toolConfig map[string]any
	)
	// BP-315: the tool-result image budget belongs HERE, not in the shared
	// Anthropic parser. It came from AIClient2API's ClaudeConverter, whose
	// output is Gemini inlineData — this driver is the only egress that nests
	// images inside a functionResponse (BP-273), so it is the only place the
	// constraint is native. Applied at the protocol layer it silently deleted
	// 59 of 64 images from a real request (sess_1d74dbe9, 2026-11-12) on a
	// channel that never had that limit, and the model — never told they were
	// gone — re-ran the same contact-sheet command 28 times and reported
	// contradictory readings of the same picture.
	//
	// Omissions carry a placeholder instead of vanishing: the upstream does
	// the same ("[Earlier image omitted: too many images in one request.
	// Re-read the file if you need to see it again.]"), and the difference
	// between "dropped silently" and "dropped and said so" is exactly the
	// loop this ticket answers.
	dropped := planToolImageBudget(req.Messages, maxToolResultImages)
	for msgIdx, msg := range req.Messages {
		switch msg.Role {
		case ir.RoleSystem:
			for _, p := range msg.Content {
				if p.Kind == "text" && p.Text != "" {
					sysParts = append(sysParts, geminiPart{Text: p.Text})
				}
			}
		case ir.RoleUser:
			c := geminiContent{Role: "user"}
			c.Parts = append(c.Parts, toGeminiParts(msg.Content)...)
			if len(c.Parts) > 0 {
				contents = append(contents, c)
			}
		case ir.RoleAssistant:
			c := geminiContent{Role: "model"}
			c.Parts = append(c.Parts, toGeminiParts(msg.Content)...)
			for _, tc := range msg.ToolCalls {
				// BP-356 (CLIProxyAPI c975104f/f7137853): Unmarshal into a map
				// silently yields nil for an array, a scalar or a TRUNCATED
				// fragment, and the old code then sent {} — the whole argument
				// set vanished. ArgsAsObject wraps a non-object as
				// {"params": …} so the model still sees what was asked.
				args := ir.ArgsAsObject(tc.Arguments)
				part := geminiPart{FunctionCall: &geminiFnCall{ID: tc.ID, Name: tc.Name, Args: args}}
				// Real signature when the experimental replay cache has one
				// (BP-44); placeholder otherwise (never nothing — the upstream
				// rejects a missing signature, BP-42).
				if replay != nil {
					if sig, ok := replay(tc.ID, tc.Name); ok {
						part.ThoughtSignature = sig
						log.Printf("antigravity: thought-signature replay: attached cached signature for call %s (%d chars)", tc.ID, len(sig))
					} else {
						part.ThoughtSignature = skipThoughtSignature
					}
				} else {
					part.ThoughtSignature = skipThoughtSignature
				}
				c.Parts = append(c.Parts, part)
			}
			if len(c.Parts) > 0 {
				contents = append(contents, c)
			}
		case ir.RoleTool:
			var payload map[string]any
			if !msg.IsError && len(msg.Content) > 0 && msg.Content[0].Kind == "text" {
				_ = json.Unmarshal([]byte(msg.Content[0].Text), &payload)
			}
			if msg.IsError {
				// BP-224: a failed tool result rides functionResponse's
				// response.error — leave it in the success payload shape and
				// the model reads the failure text as a real result and plans
				// on it (CLIProxyAPI 068fe153/81de4b9c #6838: the fix that
				// stopped dead-end loops on Bash errors).
				payload = map[string]any{"error": textOf(msg.Content)}
			}
			if payload == nil {
				payload = map[string]any{"content": textOf(msg.Content)}
			}
			name := msg.ToolName
			if name == "" {
				name = "tool"
			}
			// The result pairs its call by tool_call_id (BP-114): the upstream
			// translation fills tool_result.tool_use_id from this field, the
			// same way it fills tool_use.id on the call side. A result with no
			// id gets one from the synthetic pass below.
			fnResp := &geminiFnResult{ID: msg.ToolCallID, Name: name, Response: payload}
			// BP-273: images the client put in the tool result (screenshots)
			// ride inside the functionResponse — the egress used to read only
			// text, so the model silently never saw them.
			// BP-315: past the budget the image becomes the omission
			// placeholder instead of disappearing, so the model can tell
			// "there was a picture I cannot see" from "there was no picture".
			// The placeholder is a SIBLING of the functionResponse, not one of
			// its nested parts: Google rejects a text field inside
			// function_response.parts ("Unknown name \"text\" ... Cannot find
			// field", live probe 2026-11-12 23:15) — only inlineData nests
			// there (BP-273). AIClient2API does the same: its images and
			// placeholders follow the functionResponse in the same parts
			// array.
			var omittedNotes []geminiPart
			imgIdx := 0
			for _, p := range msg.Content {
				if p.Kind != "image" || p.ImageB64 == "" {
					continue
				}
				if dropped[[2]int{msgIdx, imgIdx}] {
					omittedNotes = append(omittedNotes, geminiPart{Text: toolImageOmitted})
				} else {
					fnResp.Parts = append(fnResp.Parts, geminiPart{InlineData: &geminiBlob{MIMEType: p.ImageMIME, Data: p.ImageB64}})
				}
				imgIdx++
			}
			parts := []geminiPart{{FunctionResp: fnResp}}
			parts = append(parts, omittedNotes...)
			contents = append(contents, geminiContent{
				Role:  "user",
				Parts: parts,
			})
		}
	}
	// BP-289 (gcp-ai 0.2.1, plugins#734): Gemini/Vertex answers three history
	// shapes with a bare 400 — a conversation ENDING with the model's turn
	// ("Requests ending with a model turn are not supported"), one OPENING
	// with it ("function call turn comes immediately after a user turn"),
	// and a user turn holding a functionResponse AND the user's own text
	// (the upstream takes those as separate turns and reports the same
	// 400). Current clients never produce them; open-ended clients (astrbot
	// family, prefill-style history) do. The rules are conditional, so
	// normal conversations marshal byte-identical.
	contents = hardenGeminiContents(contents)
	ensureAntigravityToolIDs(contents)
	// BP-257: ALL declarations go into ONE tools element.
	//
	// We used to emit one {"functionDeclarations":[decl]} per tool — 113 tools
	// became 113 separate tool objects. AIClient2API (the reference this driver
	// was ported from) keeps the caller's grouping and the Gemini family has a
	// single `tools[]` entry holding one `functionDeclarations[]` array; a
	// payload with a hundred sibling entries is not a shape it accepts.
	//
	// Field 2026-11-01: the same account answered a tool-free prompt in 6.4s
	// while a 113-tool "你好" hung until the client gave up. The tool grouping
	// was the one structural difference left.
	var decls []map[string]any
	for _, t := range req.Tools {
		decl := map[string]any{"name": t.Name}
		if t.Description != "" {
			decl["description"] = t.Description
		}
		if t.Parameters != nil {
			// The endpoint accepts only the narrow Gemini schema subset;
			// OpenAI-style extras ($schema, additionalProperties, min/max…,
			// nested "schema" keys) trigger 400 Unknown name — reduce first.
			if cleaned := cleanGeminiSchema(t.Parameters); cleaned != nil {
				if m, ok := cleaned.(map[string]any); ok && len(m) > 0 {
					decl["parameters"] = m
				}
			}
		}
		decls = append(decls, decl)
	}
	if len(decls) > 0 {
		tools = append(tools, map[string]any{"functionDeclarations": decls})
	}
	if len(tools) > 0 {
		// BP-356 (CLIProxyAPI aa1389a3/c8419674): a NAMED tool_choice must
		// become allowedFunctionNames. The old code read only
		// req.ToolChoice.(string), so "required" became mode:ANY with no name
		// — the model was free to call ANY tool even when the client asked for
		// one specific function (Anthropic's {"type":"tool","name":"x"} lost
		// its name entirely). aistudio has always written it (BP-326).
		//
		// The two shapes differ too: a bare string normalizes to "required"
		// with no name, and req.ToolChoiceName carries a separately-parsed
		// name (Anthropic ingress). NormalizeToolChoice covers the map shape
		// clients send natively.
		choice, name, _ := ir.NormalizeToolChoice(req.ToolChoice)
		if name == "" {
			name = req.ToolChoiceName
		}
		fc := map[string]any{"mode": "AUTO"}
		switch choice {
		case "none":
			fc["mode"] = "NONE"
		case "required", "any":
			fc["mode"] = "ANY"
			if name != "" {
				fc["allowedFunctionNames"] = []string{name}
			}
		}
		// A name with no choice at all still means "call this one" — the
		// Anthropic ingress fills ToolChoiceName without a ToolChoice string.
		if name != "" && fc["mode"] == "AUTO" {
			fc["mode"] = "ANY"
			fc["allowedFunctionNames"] = []string{name}
		}
		toolConfig = map[string]any{"functionCallingConfig": fc}
	}
	if req.Temperature != nil {
		genConfig["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		genConfig["topP"] = *req.TopP
	}
	if req.TopK != nil {
		genConfig["topK"] = *req.TopK
	}
	// BP-257: maxOutputTokens is only sent for CLAUDE models.
	//
	// AIClient2API (the reference this driver was ported from, and the one the
	// user confirms worked) deletes it for every non-Claude model:
	//
	//	if (!isClaudeModel && template.request.generationConfig?.maxOutputTokens !== undefined) {
	//	    delete template.request.generationConfig.maxOutputTokens;
	//	}
	//
	// It first CLAMPS the value to the model's catalogue maximum, which for
	// gemini-3-flash is 65536 and for gemini-3-pro 65535 — but for the Gemini
	// family the field is then removed outright. We were forwarding the
	// client's value (ZCode asks for 32768) on every request, which is the one
	// structural difference between our payload and the one that is known to
	// work. The Gemini side picks its own output budget.
	//
	// Claude keeps the field: that endpoint bills thinking against it, and the
	// reference clamps rather than deletes there.
	if req.MaxTokens > 0 && strings.HasPrefix(upstreamModel, "claude-") {
		genConfig["maxOutputTokens"] = req.MaxTokens
	}
	if len(req.Stop) > 0 {
		genConfig["stopSequences"] = req.Stop
	}
	if req.Thinking != nil && req.Thinking.Enabled {
		// includeThoughts is ALWAYS the camelCase key: the snake_case
		// include_thoughts addresses the same proto oneof and an upstream
		// level-config pass that adds the camelCase name makes Google reject
		// the request with 400 (_include_thoughts is already set) — the exact
		// failure AIClient2API fixed in 95e29ca. Only ever emit the camelCase
		// form, and only the surviving branch's key (budget XOR level).
		thinking := map[string]any{"includeThoughts": true}
		if strings.HasPrefix(upstreamModel, "claude-") {
			// Claude via antigravity bills thinking by budget; the level
			// vocabulary is not registered there. upstreamModel is already
			// normalized at the top of this function, so the bare name is
			// what arrives here (BP-113: the display form gemini-claude-*
			// became claude-* before the payload was assembled).
			if req.Thinking.BudgetTokens > 0 {
				// BP-372 (CLIProxyAPI b11aacdd2b): thinking and output share
				// one pipe, so the budget must sit BELOW the output cap; and
				// Claude rejects a budget under 1024 outright. A budget
				// squeezed below the floor means the caller asked for
				// thinking they cannot have — drop the whole thinkingConfig
				// rather than send an invalid one.
				budget := req.Thinking.BudgetTokens
				if req.MaxTokens > 0 && budget >= req.MaxTokens {
					budget = req.MaxTokens - 1
				}
				if budget < minClaudeThinkingBudget {
					thinking = nil
				} else {
					thinking["thinkingBudget"] = budget
				}
			} else if req.Thinking.Level != "" {
				thinking["thinkingLevel"] = strings.ToUpper(req.Thinking.Level)
			}
		} else {
			// Gemini 3.x family is level-based; a client budget converts to
			// the nearest band (AIClient2API deletes thinkingBudget for these
			// models rather than sending it).
			level := req.Thinking.Level
			if level == "" {
				level = ir.LevelFromBudget(req.Thinking.BudgetTokens)
			}
			if level != "" {
				thinking["thinkingLevel"] = strings.ToUpper(level)
			}
		}
		if thinking != nil {
			genConfig["thinkingConfig"] = thinking
		}
	} else if req.RequestedEffort != "" {
		genConfig["thinkingConfig"] = map[string]any{
			"thinkingLevel":   strings.ToUpper(req.RequestedEffort),
			"includeThoughts": true,
		}
	}

	inner := map[string]any{"contents": contents}
	// BP-314: request.sessionId, a STABLE id derived from the first user text.
	//
	// AIClient2API (the project this driver was ported from, and the one whose
	// behaviour is known to work against the real upstream) always sets it:
	//
	//	template.request.sessionId = generateStableSessionID(template);
	//	// sha256(first user text) → first 8 bytes as uint64, & 0x7FFF… → "-" + n
	//
	// We never sent it at all. The upstream keys conversation continuity and
	// prefix caching off this field, so omitting it made every request look
	// like a brand-new session — the one structural difference left between our
	// payload and the IDE's. It is stable ON PURPOSE: the same conversation
	// prefix must yield the same id, otherwise the upstream's cache never hits.
	//
	// Image requests are stateless and skip it (image.go builds its own inner
	// and does not call this function).
	if sid := stableSessionID(contents); sid != "" {
		inner["sessionId"] = sid
	}
	if len(sysParts) > 0 {
		// BP-358 (CLIProxyAPI 38067a29): the upstream expects the same shape a
		// content turn has — an explicit role plus exactly ONE part — and the
		// role-less multi-part form was accepted only by luck. Join the texts
		// (the same string a client would have sent as one system message) and
		// send it as a single part.
		texts := make([]string, 0, len(sysParts))
		for _, p := range sysParts {
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		inner["systemInstruction"] = map[string]any{
			"role":  "user",
			"parts": []geminiPart{{Text: strings.Join(texts, sepDouble)}},
		}
	}
	if len(tools) > 0 {
		inner["tools"] = tools
	}
	if toolConfig != nil {
		inner["toolConfig"] = toolConfig
	}
	if len(genConfig) > 0 {
		inner["generationConfig"] = genConfig
	}
	innerRaw, err := json.Marshal(inner)
	if err != nil {
		return nil, err
	}
	// BP-340: the agent envelope (requestId shape + labels, including the
	// credential's own model enum) is what the Gemini 4 band validates. A bare
	// hex requestId without labels answers 404 NOT_FOUND on a healthy account
	// even with the right User-Agent (measured 2026-11-25).
	ids := newAgentIDs(1)
	requestID := ids.requestID()
	labels := ids.labels(upstreamModel, "")
	if env != nil {
		if env.RequestID != "" {
			requestID = env.RequestID
		}
		if env.Labels != nil {
			labels = env.Labels
		}
	}
	// BP-340: the catalog id wins over the routed id for the Gemini 4 band.
	wireModel := upstreamModel
	if env != nil && env.UpstreamID != "" {
		wireModel = env.UpstreamID
	}
	// Fold the labels into the inner request document.
	var innerDoc map[string]json.RawMessage
	if err := json.Unmarshal(innerRaw, &innerDoc); err == nil {
		if lb, err := json.Marshal(labels); err == nil {
			innerDoc["labels"] = lb
			if merged, err := json.Marshal(innerDoc); err == nil {
				innerRaw = merged
			}
		}
	}
	outer := v1InternalRequest{
		Project:     project,
		Model:       wireModel,
		RequestType: "agent",
		// BP-338: the body-level identity must match the HTTP User-Agent —
		// the version gate reads the client identity, and a hub-UA header
		// with a bare "antigravity" body field is a mixed fingerprint.
		UserAgent: uaForModel(upstreamModel),
		RequestID: requestID,
		Request:   innerRaw,
	}
	return json.Marshal(outer)
}

func toGeminiParts(parts []ir.ContentPart) []geminiPart {
	var out []geminiPart
	for _, p := range parts {
		switch p.Kind {
		case "text":
			if p.Text != "" {
				out = append(out, geminiPart{Text: p.Text})
			}
		case "image":
			if p.ImageB64 != "" {
				out = append(out, geminiPart{InlineData: &geminiBlob{MIMEType: p.ImageMIME, Data: p.ImageB64}})
			}
		}
	}
	return out
}

func textOf(parts []ir.ContentPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Kind == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func mapFinish(reason string) ir.StopReason {
	switch strings.ToUpper(reason) {
	case "STOP":
		return ir.StopEnd
	case "MAX_TOKENS":
		return ir.StopLength
	// BP-272 (CLIProxyAPI 24b0454811): the vendor's refusal vocabulary also
	// includes SPII (sensitive personal info), IMAGE_SAFETY and
	// MALFORMED_RESPONSE; letting them fall to the default read as a quiet
	// empty success instead of the refusal the vendor meant.
	//
	// BP-335 (CLIProxyAPI 2c8b32fd, 2026-11-21) completes the list:
	// UNEXPECTED_TOOL_CALL, LANGUAGE and NO_IMAGE are refusals too, and OTHER
	// is the vendor's catch-all for "this turn is not a normal answer".
	// Falling through to StopEnd made each of them read as a clean finish:
	// sticky stayed, nothing retried, and the client got a short answer with
	// no hint that the vendor refused.
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST",
		"SPII", "IMAGE_SAFETY", "MALFORMED_RESPONSE",
		"UNEXPECTED_TOOL_CALL", "LANGUAGE", "NO_IMAGE", "OTHER":
		return ir.StopContentFilter
	default:
		return ir.StopEnd
	}
}

// classifyHTTP maps a non-200 response into the normalized error taxonomy.
// detectFrameError surfaces an "error" object inside a 200 SSE frame
// (ticket 36). Status derivation: numeric code when HTTP-shaped, else the
// google.rpc status string (RESOURCE_EXHAUSTED → 429 so the quota-reset
// parser applies); unknown shapes fall back to 500 (transport-style).
func detectFrameError(payload, upstreamModel string) *uperr.Error {
	if !strings.Contains(payload, `"error"`) {
		return nil
	}
	var doc struct {
		Error struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		return nil
	}
	if doc.Error.Message == "" && doc.Error.Status == "" && doc.Error.Code == nil {
		return nil
	}
	status := 500
	if n, ok := doc.Error.Code.(float64); ok && n >= 400 && n <= 599 {
		status = int(n)
	} else {
		switch strings.ToUpper(doc.Error.Status) {
		case "RESOURCE_EXHAUSTED":
			status = 429
		case "UNAUTHENTICATED":
			status = 401
		case "PERMISSION_DENIED":
			status = 403
		case "INVALID_ARGUMENT", "FAILED_PRECONDITION":
			status = 400
		}
	}
	return classifyHTTP(status, []byte(payload), upstreamModel)
}

func classifyHTTP(status int, body []byte, upstreamModel string) *uperr.Error {
	text := string(body)
	lower := strings.ToLower(text)
	switch {
	case status == 401 || status == 403 && strings.Contains(lower, "credential"):
		return uperr.New(uperr.ClassAuth, status, "antigravity: %s", truncate(body, 300))
	case status >= 500 && isCapacityExhausted(lower):
		// BP-314: "No capacity available for model <name> on the server"
		// (503 UNAVAILABLE, details reason=MODEL_CAPACITY_EXHAUSTED) is a
		// CAPACITY event on ONE model — not a sick account and not a quota wall.
		//
		// Field 2026-11-12 16:40: all three antigravity accounts answered this
		// for gemini-3.8-flash-high inside the same second, while the SAME
		// accounts answered gemini-3-flash / gemini-2.5-flash /
		// claude-sonnet-4-6 / gemini-3.1-flash-image with 200 in ~1.1s, and
		// retrieveUserQuotaSummary reported five_hour=100%, weekly=94%. The
		// accounts were healthy; Google simply had no server for that model.
		//
		// ClassTransport was worse than useless here: it is ROTATABLE, so the
		// gateway walked every account of the pool onto the same capacity wall
		// (three upstream hits per request, each a fresh 503) and told the
		// client "upstream transport failure" — a gateway bug — for what is
		// really "wait, don't switch". ClassUpstreamBusy is that verdict: no
		// account penalty, a short channel+model pause, and an honest
		// 429/Retry-After to the client.
		e := uperr.New(uperr.ClassUpstreamBusy, status, "antigravity: %s", truncate(body, 300))
		if upstreamModel != "" {
			e.Model = upstreamModel
		}
		// BP-358 (CLIProxyAPI ae3d80f7): the capacity 503 carries its own
		// RetryInfo in the BODY ("retryDelay": "17s") — the header is often
		// absent through a middlebox. Applying the body's own number is what
		// turns "wait, don't switch" into a precise pause instead of the
		// channel's default.
		if reset := parseQuotaReset(text); !reset.IsZero() {
			e.ResetAt = reset
		}
		return e
	case status == 429 || strings.Contains(lower, "resource_exhausted") || strings.Contains(lower, "quota"):
		reset := parseQuotaReset(text)
		e := uperr.New(uperr.ClassSoftRate, status, "antigravity: %s", truncate(body, 300))
		e.ResetAt = reset
		// The delay/reset the body names IS the quota bucket's own boundary
		// (5h / weekly): a hard number, not our guess (BP-135).
		e.ResetHard = !reset.IsZero()
		// Antigravity serves native Gemini and 3P (Claude/GPT) from separate
		// quota ledgers (AIClient2API antigravity-quota-family.js). Google's
		// own 429 ("RESOURCE_EXHAUSTED", "Quota exceeded for quota metric …")
		// names no model, and the old body-contains-"model" heuristic left
		// e.Model empty — so one family's 429 cooled the WHOLE account and
		// took the other family's healthy quota down with it. Every 429 now
		// holds the model that was actually asked for.
		if upstreamModel != "" {
			e.Model = upstreamModel
		}
		// BP-335 (sub2api #8973): a "bare" 429 — no ErrorInfo details and no
		// reset moment anywhere in the body — is request-scoped. Google answers
		// it both for a throttled account and for a single request it refuses
		// to serve, and in the second case every account gets the same answer.
		// Cooling each one walks the pool offline for everyone; the gateway
		// therefore cools at most ONE account per request for this shape.
		// A 429 that names a reset moment is a real per-account window and is
		// left alone.
		if reset.IsZero() && !strings.Contains(lower, "errorinfo") && !strings.Contains(lower, "details") {
			e.RequestScoped = true
		}
		return e
	case status == 403:
		if uperr.IsEdgeBlock(body) {
			return uperr.EdgeBlocked(status, "antigravity: edge blocked: %s", truncate(body, 300))
		}
		if isTOSViolation(lower) {
			// Google disabled the ACCOUNT for a Terms-of-Service violation
			// (google.rpc.ErrorInfo reason=TOS_VIOLATION with an appeal_url).
			// BP-292: this used to land in the ClassWAF bucket, whose pool
			// handling is a 60-second rest — so the banned account returned to
			// rotation every minute and was re-selected on every turn, firing a
			// fresh 403 upstream each time, while the client was told "upstream
			// edge blocked the request". Field case: xchu2693@gmail.com was
			// disabled 2026-11-06 03:19 and kept being tried on 2026-11-07.
			// A ban is per Google identity, so the pool must take this account
			// out for its 7-day rest and let the sibling accounts (verified 200
			// on the same egress) serve the turn.
			return uperr.New(uperr.ClassAccountRestricted, status,
				"antigravity: account disabled by upstream (TOS violation, appeal required): %s", truncate(body, 300))
		}
		return uperr.New(uperr.ClassWAF, status, "antigravity: %s", truncate(body, 300))
	case status == 400:
		// BP-357 (CLIProxyAPI ff9339fe): an INPUT-TOO-LONG 400 is not an
		// ordinary bad request — no account, no retry and no smaller model can
		// make the prompt fit, and a client that does not hear "compact and
		// retry" resends the identical oversized body until it gives up.
		// MarkOverflow recognises Google's families ("input token count
		// exceeds the maximum", "prompt is too long", the Chinese forms) and
		// leaves a pace worded sentence alone (BP-232 decides first).
		return uperr.MarkOverflow(uperr.New(uperr.ClassBadRequest, status, "antigravity: %s", truncate(body, 300)), text)
	case status == 408:
		// BP-335 (sub2api #8968): a 408 is the upstream timing out on
		// THIS request — not the account's fault, and another account hits
		// the same slow upstream. The generic default used to charge a
		// strike for it.
		return uperr.RequestTimeout(status, "%s", truncate(body, 300))
	case status >= 500:
		return uperr.New(uperr.ClassTransport, status, "antigravity: %s", truncate(body, 300))
	default:
		return uperr.New(uperr.ClassInternal, status, "antigravity: %s", truncate(body, 300))
	}
}

// isCapacityExhausted reports whether an upstream 5xx body says "the server
// has no capacity for THIS MODEL" — Google's MODEL_CAPACITY_EXHAUSTED (503
// UNAVAILABLE, "No capacity available for model <name> on the server") and the
// same wording without the structured reason. Expects the lowercased body.
//
// Distinct from RESOURCE_EXHAUSTED, which is a QUOTA wall (429) and belongs to
// the account's own ledger; this one is about Google's fleet and says nothing
// about the account, the quota, or the request.
func isCapacityExhausted(lower string) bool {
	if strings.Contains(lower, "model_capacity_exhausted") {
		return true
	}
	return strings.Contains(lower, "no capacity available")
}

// sessionIDLegacyMask reproduces the pre-BP-335 id shape ("-"+positive decimal).
// Kept as a fallback switch: BP-335 changes the wire format, and if the upstream
// ever refuses the signed form this flips back without a rebuild of the logic.
var sessionIDLegacyMask atomic.Bool

// SetLegacySessionID restores the old all-positive, dash-prefixed session id.
// Exposed for a rollback if the signed form is ever rejected upstream.
func SetLegacySessionID(v bool) { sessionIDLegacyMask.Store(v) }

// stableSessionID derives the upstream's request.sessionId from the FIRST
// user text.
//
// BP-314 shape (the fallback):  hash = sha256(firstUserText); n = first 8 bytes
// big-endian; id = "-" + (n & 0x7FFFFFFFFFFFFFFF) — always positive, always
// dash-prefixed. AIClient2API's generateStableSessionID does exactly this.
//
// BP-335 shape (the default; CLIProxyAPI 55e5a7ea, 2026-11-22): the Hub's real
// ids are SIGNED int64 — both signs occur. A generator that can only produce
// one sign (and always prefixes a dash) is a fingerprintable deviation from the
// native client, which is what this field exists to imitate. So the raw int64
// is used, its own sign intact, and the dash appears only for negative values.
//
// Stability is the point in BOTH shapes: the same conversation prefix must map
// to the same id so the upstream can treat consecutive turns as one session
// (prefix cache and conversation continuity). A random id — or none at all,
// which is what we did before BP-314 — makes every turn look like a fresh
// conversation.
//
// Returns "" when there is no user text to hash (nothing to key on).
func stableSessionID(contents []geminiContent) string {
	for _, c := range contents {
		if c.Role != "user" {
			continue
		}
		for _, p := range c.Parts {
			if p.Text == "" {
				continue
			}
			sum := sha256.Sum256([]byte(p.Text))
			if sessionIDLegacyMask.Load() {
				n := binary.BigEndian.Uint64(sum[:8]) & 0x7FFFFFFFFFFFFFFF
				return "-" + strconv.FormatUint(n, 10)
			}
			// Signed: reinterpret the same bytes as int64 so the sign is
			// whatever the hash produced, and let FormatInt add the "-" only
			// when the value is actually negative.
			return strconv.FormatInt(int64(binary.BigEndian.Uint64(sum[:8])), 10)
		}
	}
	return ""
}

// isTOSViolation reports whether a 403 body is Google disabling the account
// for a Terms-of-Service violation rather than an edge/Cloudflare refusal.
// The structured marker is the ErrorInfo `reason` (surfaced verbatim in the
// details array); the message wording is the fallback for shapes that drop the
// details array. Expects the already-lowercased body.
func isTOSViolation(lower string) bool {
	if strings.Contains(lower, "tos_violation") {
		return true
	}
	// "This service has been disabled in this account for violation of Terms
	// of Service." — the appeal wording, not the account-specific ban text
	// other products use ("account has been restricted"), which is what keeps a
	// generic 403 on the WAF path.
	return strings.Contains(lower, "violation of terms of service")
}

// bodyQuotaSentinels: the text-form quota rejection announces itself in the
// stream body (magpie 2ba62f7f field wording). Lowercased for matching.
var bodyQuotaSentinels = []string{
	"individual quota reached",
	"exhausted your capacity on this model",
}

// bodyQuotaScanBytes bounds the sentinel scan: the rejection IS the whole
// turn (a sentence or two); once the answer has walked past the window it is
// a real completion and stops paying for the check.
const bodyQuotaScanBytes = 4096

// bodyQuotaReject turns a quota rejection that arrived as MODEL TEXT into the
// soft-rate error the pool already understands (model-scoped rest, no account
// penalty). The stated "Resets in 1h18m40s" is the Go-duration form
// (magpie c5f2a67d); without a parseable reset the pool's ordinary soft
// backoff applies (uperr.ResetAt stays zero).
func bodyQuotaReject(text, upstreamModel string) *uperr.Error {
	if len(text) > bodyQuotaScanBytes {
		return nil
	}
	lower := strings.ToLower(text)
	for _, s := range bodyQuotaSentinels {
		if !strings.Contains(lower, s) {
			continue
		}
		e := uperr.New(uperr.ClassSoftRate, 429,
			"antigravity: model quota exhausted (stated in the stream body): %s", strings.TrimSpace(text))
		e.Model = upstreamModel
		if d := parseGoDurationReset(lower); d > 0 {
			e.ResetAt = time.Now().Add(d)
		}
		return e
	}
	return nil
}

// parseGoDurationReset reads "Resets in 1h18m40s" out of the lowercased
// rejection text and parses the duration token. Returns 0 when absent or
// unparseable — the caller then falls back to the plain soft backoff.
func parseGoDurationReset(lower string) time.Duration {
	const marker = "resets in "
	i := strings.Index(lower, marker)
	if i < 0 {
		return 0
	}
	rest := strings.TrimLeft(lower[i+len(marker):], " \t")
	end := 0
	for end < len(rest) {
		c := rest[end]
		if (c >= '0' && c <= '9') || c == 'h' || c == 'm' || c == 's' {
			end++
			continue
		}
		// A dot only belongs to the token when it starts a fraction
		// ("1.5h"); after a unit it is sentence punctuation ("1h18m40s.").
		if c == '.' && end+1 < len(rest) && rest[end+1] >= '0' && rest[end+1] <= '9' {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return 0
	}
	d, err := time.ParseDuration(rest[:end])
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// parseQuotaReset extracts a precise reset moment from a QuotaFailure body.
// Recognized shapes: google.rpc.QuotaFailure details with metadata, a
// "quotaResetDelay":"537s" or "retryDelay":"537s" field, or an RFC3339
// resetTime. Returns the zero time when nothing parseable is found.
func parseQuotaReset(text string) time.Time {
	// retryDelay / quotaResetDelay in seconds: "537s" or plain number.
	for _, key := range []string{`"quotaResetDelay"`, `"retryDelay"`} {
		if v := findStringField(text, key); v != "" {
			if d := parseDelay(v); d > 0 {
				return time.Now().Add(d)
			}
		}
	}
	for _, key := range []string{`"resetTime"`, `"quotaResetTime"`} {
		if v := findStringField(text, key); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

func findStringField(text, key string) string {
	idx := strings.Index(text, key)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(key):]
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return ""
	}
	rest = strings.TrimSpace(rest[colon+1:])
	if !strings.HasPrefix(rest, `"`) {
		return ""
	}
	rest = rest[1:]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func parseDelay(v string) time.Duration {
	v = strings.TrimSpace(v)
	if strings.HasSuffix(v, "s") {
		v = strings.TrimSuffix(v, "s")
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
		return time.Duration(f * float64(time.Second))
	}
	return 0
}

func truncate(b []byte, n int) string {
	// BP-373: delegate to the rune-safe cutter — upstream bodies are
	// often Chinese and a byte cut mid-rune serializes as U+FFFD.
	return uperr.Truncate(string(b), n)
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(b)
}
