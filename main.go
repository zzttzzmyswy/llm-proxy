package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

)

// version is reported in the startup log and on the admin page.
const version = "0.16.2"

// The configuration layer lives in scheme.go: this process runs exactly one
// scheme file, and that file is the only source of upstream, VLM and routing
// settings. The values below are the published snapshot of the loaded pair.

// cfg is the main configuration file's contents (listen port, active scheme
// name, admin password).
var cfg Config

// scheme is the active scheme, resolved. Requests read their upstream, vision
// model and model table from it, so there is no global upstream to fall back to.
var scheme *Scheme

// cfgMu guards cfg and scheme. Readers take a snapshot under RLock and use that
// copy for the rest of the request, so a config saved from the admin page is
// never observed half-applied. The lock is never held across I/O.
var cfgMu sync.RWMutex

// currentConfig returns a snapshot of the running config.
func currentConfig() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

// currentScheme returns the active scheme. The pointer is published whole and
// never mutated afterwards, so callers may read it freely.
func currentScheme() *Scheme {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return scheme
}

// RouteEntry is one resolved routing entry: the upstream model name and whether
// that model natively accepts image input. A route always belongs to the active
// scheme's single text upstream, so there is no upstream field to select.
//
// SupportsImage declares that the upstream model handles image input natively, so
// image-carrying requests bound for this route skip the builtin VLM describe pass
// and go to the model straight.
type RouteEntry struct {
	Model         string
	SupportsImage bool
}

// reqConfig is the configuration one request runs against. A handler takes it
// once at entry and threads it through routing, the VLM pass, request building,
// retries and response reading. Taking a fresh snapshot at each step would let a
// config saved mid-request pair the model chosen before the save with the
// upstream URL and key read after it.
type reqConfig struct {
	cfg Config
	// scheme is the active scheme this request was snapshotted against. Its
	// routes, text upstream and describe pass are the only ones this request uses.
	scheme *Scheme
	// up is the upstream this request is bound to: the scheme's text upstream once
	// routing has picked a route, or the VLM/chat upstream for those calls.
	up Upstream
	// vlm is the describe pass this request uses, or nil when the scheme disables
	// it. It lives on the request so a describe call cannot pick up one scheme's
	// model and another's upstream after a mid-request config save.
	vlm *VLMScheme
}

// snapshotConfig captures the running config and scheme under a single read lock,
// so both come from the same published version.
func snapshotConfig() reqConfig {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return reqConfig{cfg: cfg, scheme: scheme}
}

// forUpstream binds rc to one resolved upstream, so every helper below answers
// from that upstream. Handlers call it as soon as routing has chosen the target
// and pass the result down, so a single request cannot send with one upstream's
// key and another's timeout.
func (rc reqConfig) forUpstream(up Upstream) reqConfig {
	rc.up = up
	return rc
}

// textUpstream is the scheme's text upstream: what /v1/messages traffic goes to
// once routing has chosen a model. A nil scheme has no upstream at all, which the
// handlers report rather than papering over with a built-in default — there are no
// global upstream settings to fall back to.
func (rc reqConfig) textUpstream() (Upstream, bool) {
	if rc.scheme == nil {
		return Upstream{}, false
	}
	return rc.scheme.Text, true
}

// routeTarget resolves the routing target for a client model name.
//
// Lookup order:
//  1. an alias the scheme declares, matched exactly;
//  2. a composed name — Claude Code does not ask for "sonnet", it asks for
//     "claude-sonnet-4-5-20250929" — mapped to the scheme's sonnet/opus/haiku
//     entry, whichever the name mentions. haiku already inherits sonnet when the
//     scheme leaves it out (buildSchemeRoutes), so an undeclared haiku still
//     resolves when sonnet is declared;
//  3. otherwise the name is passed through to the text upstream unchanged, which
//     is what lets a client name an upstream model directly without a mapping.
//
// Step 2 never invents a target: a family whose alias the scheme does not declare
// falls through to step 3, so a scheme that maps only sonnet does not silently
// send an opus request to the sonnet model.
func (rc reqConfig) routeTarget(model string) RouteEntry {
	if rc.scheme != nil {
		if e, ok := rc.scheme.Routes[model]; ok {
			return e
		}
		for _, family := range []string{"opus", "haiku", "sonnet"} {
			if !strings.Contains(model, family) {
				continue
			}
			if e, ok := rc.scheme.Routes[family]; ok {
				return e
			}
			break
		}
	}
	return RouteEntry{Model: model}
}

// visionModel is the model the describe pass sends images to, or "" when the
// scheme disables image description.
func (rc reqConfig) visionModel() string {
	if rc.vlm == nil {
		return ""
	}
	return rc.vlm.Model
}

// visionMaxTokens is the describe call's output cap.
func (rc reqConfig) visionMaxTokens() int {
	if rc.vlm == nil {
		return 0
	}
	return rc.vlm.MaxTokens
}

// apiKey returns the bound upstream's key.
func (rc reqConfig) apiKey() string { return rc.up.Key }

func (rc reqConfig) headerTimeout() time.Duration { return rc.up.HeaderTimeout }

func (rc reqConfig) bodyIdle() time.Duration { return rc.up.BodyIdle }

func (rc reqConfig) maxRetries() int { return rc.up.MaxRetries }

// anthropicMessagesURL returns the bound upstream's Anthropic /v1/messages
// endpoint.
func (rc reqConfig) anthropicMessagesURL() string {
	return anthropicMessagesEndpoint(rc.up.URL)
}

// openAICompletionsURL returns the bound upstream's OpenAI chat-completions
// endpoint. The configured URL may be a base URL (path appended) or already carry
// the full /chat/completions endpoint.
func (rc reqConfig) openAICompletionsURL() string {
	return openAICompletionsEndpoint(rc.up.URL)
}

func (rc reqConfig) httpClient() *http.Client {
	return &http.Client{Transport: upstreamTransport(rc.headerTimeout()), Timeout: 0}
}

// maxUpstreamTransports bounds how many transport pools are retained. Only a
// config save that changes header_timeout_seconds introduces a new one, so the
// bound is never reached in practice; it exists so that a pathological sequence
// of edits cannot grow the map without limit.
const maxUpstreamTransports = 8

// upstreamTransports caches one transport per header timeout. A transport owns a
// connection pool, and a fresh one per request strands every connection it
// opened: nothing closes an abandoned transport's idle connections, so the
// process accumulates open sockets to the upstream until it runs out of file
// descriptors. Production showed 1046 ESTABLISHED sockets after two days, all to
// the upstream, with the count only ever rising.
//
// The cache is keyed by the header timeout because that is the only per-config
// field of the transport. Reusing it across requests — and across a config save
// that leaves the timeout alone — is what keeps the idle pool from being
// orphaned. Transports are safe for concurrent use, so one per timeout is all
// that is needed.
var (
	upstreamTransportsMu sync.Mutex
	upstreamTransports   = map[time.Duration]*http.Transport{}
)

// upstreamTransport returns the shared transport for a header timeout.
func upstreamTransport(headerTimeout time.Duration) *http.Transport {
	upstreamTransportsMu.Lock()
	defer upstreamTransportsMu.Unlock()
	if t, ok := upstreamTransports[headerTimeout]; ok {
		return t
	}
	if len(upstreamTransports) >= maxUpstreamTransports {
		// Retire the whole set rather than let it grow. Closing each pool's idle
		// connections is the step the per-request transports never took.
		for _, stale := range upstreamTransports {
			stale.CloseIdleConnections()
		}
		clear(upstreamTransports)
	}
	t := newUpstreamTransport(headerTimeout)
	upstreamTransports[headerTimeout] = t
	return t
}

// newUpstreamTransport builds the transport every upstream call goes through.
func newUpstreamTransport(headerTimeout time.Duration) *http.Transport {
	return &http.Transport{
		DisableCompression:    true,
		ResponseHeaderTimeout: headerTimeout,
		// Resolve through the caching dialer so a flaky local resolver cannot
		// fail a request a recent lookup already answered.
		DialContext: upstreamDial.DialContext,
		// A custom dial hook suppresses net/http's automatic HTTP/2 setup, and
		// the upstream gateway serves HTTP/2 — keep it.
		ForceAttemptHTTP2: true,
	}
}

// adminToken returns the admin page password, preferring LLM_PROXY_ADMIN_TOKEN
// so it does not have to be stored in plaintext in a config file. An empty token
// disables the admin page entirely.
func adminToken() string {
	if t := os.Getenv("LLM_PROXY_ADMIN_TOKEN"); t != "" {
		return t
	}
	return currentConfig().Admin.Token
}

type flushWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

// retryBackoffs is the sleep between retry attempts.
var retryBackoffs = []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}

func retryBackoff(attempt int) time.Duration {
	if attempt < len(retryBackoffs) {
		return retryBackoffs[attempt]
	}
	return retryBackoffs[len(retryBackoffs)-1]
}

// isRetryableError reports whether a failed upstream request is worth a fresh
// attempt: transient network failures (timeouts, resets, EOF) for which a
// retry is likely to succeed. Whether the client itself gave up is judged in
// postUpstream via ctx.Err(), not here — the upstream's own response-header
// timeout can surface as a deadline error that is exactly what should be
// retried.
func isRetryableError(err error) bool {
	if err == nil {
		return false
	}
	// A resolver failure is transient far more often than not — SERVFAIL and
	// REFUSED say nothing about the upstream, and a dropped UDP query surfaces as
	// a read timeout — so it earns another attempt. NXDOMAIN is the exception: it
	// is a definitive answer, and retrying only delays the error a bad upstream
	// URL deserves. Production hit the SERVFAIL case: the proxy answered 502 on
	// the first "server misbehaving" without retrying at all.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return !dnsErr.IsNotFound
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	for _, frag := range []string{
		"timeout awaiting response headers",
		"connection reset by peer",
		"unexpected EOF",
		"EOF",
		"connection refused",
		"broken pipe",
		"TLS handshake timeout",
		"server closed idle connection",
	} {
		if strings.Contains(err.Error(), frag) {
			return true
		}
	}
	return false
}

// isRetryableStatus reports whether an upstream HTTP status warrants a retry.
// The sophnet gateway itself answers transient failures with 503
// ("Connection error, please retry"), so 5xx (and 429) are retried.
func isRetryableStatus(code int) bool {
	switch code {
	case 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// doPostAttempt issues a single POST, honoring the client context so a
// disconnected client aborts the upstream call.
func doPostAttempt(ctx context.Context, url string, body []byte, headers map[string]string, rc reqConfig) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return rc.httpClient().Do(req)
}

// postUpstream issues an HTTP POST, retrying transient network errors and
// retryable statuses up to the configured retry count. The last response (even a
// retryable status) is returned once retries are exhausted; the caller owns
// closing its body.
func postUpstream(ctx context.Context, url string, body []byte, headers map[string]string, rc reqConfig) (*http.Response, error) {
	max := rc.maxRetries()
	for attempt := 0; ; attempt++ {
		resp, err := doPostAttempt(ctx, url, body, headers, rc)
		if err == nil && !(attempt < max && isRetryableStatus(resp.StatusCode)) {
			return resp, nil
		}
		if err != nil {
			// A client that gave up (canceled or past its own deadline) is not
			// worth retrying for: the re-sent result would have no receiver.
			if attempt >= max || ctx.Err() != nil || !isRetryableError(err) {
				return nil, err
			}
			log.Printf("[RETRY] attempt=%d err=%v\n", attempt+1, err)
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			log.Printf("[RETRY] attempt=%d status=%d\n", attempt+1, resp.StatusCode)
		}
		time.Sleep(retryBackoff(attempt))
	}
}

// errBodyIdle is returned by idleReader when no data arrived within the idle
// window.
var errBodyIdle = errors.New("upstream body idle timeout")

// idleReader bounds the silence while reading an upstream response body. Read
// returns errBodyIdle if no data arrives within idle. The underlying blocked
// read is unwound when the caller closes the response body (transport abort),
// so the per-read goroutine is short-lived.
type idleReader struct {
	r    io.Reader
	idle time.Duration
}

func (t *idleReader) Read(p []byte) (int, error) {
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := t.r.Read(p)
		ch <- result{n, err}
	}()
	timer := time.NewTimer(t.idle)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.n, r.err
	case <-timer.C:
		return 0, errBodyIdle
	}
}

// newIdleReader wraps r with an idle timeout. A zero or negative idle returns r
// unchanged (no timeout).
func newIdleReader(r io.Reader, idle time.Duration) io.Reader {
	if idle <= 0 {
		return r
	}
	return &idleReader{r: r, idle: idle}
}

// anthropicErrorEnvelope renders an error body in the Anthropic error shape so
// clients parse it cleanly instead of receiving an opaque text body.
func anthropicErrorEnvelope(errType, message string) []byte {
	payload, err := json.Marshal(map[string]interface{}{
		"type": "error",
		"error": map[string]interface{}{
			"type":    errType,
			"message": message,
		},
	})
	if err != nil {
		return []byte(`{"type":"error","error":{"type":"api_error","message":"upstream error"}}`)
	}
	return payload
}

// sseErrorFrame returns a terminal Anthropic error SSE event block. Claude Code
// treats an `error` event as the end of the stream, so a stalled stream that is
// cut off this way surfaces as an error instead of hanging.
func sseErrorFrame(errType, message string) string {
	return "event: error\ndata: " + string(anthropicErrorEnvelope(errType, message)) + "\n\n"
}

func main() {
	if err := loadConfig(); err != nil {
		log.Fatalf("config: %v", err)
	}

	http.HandleFunc("/v1/messages", handleMessages)
	http.HandleFunc("/v1/chat/completions", handleChatCompletions)
	registerAdmin()

	c := currentConfig()
	s := currentScheme()
	log.Printf("llm-proxy %s :%d | scheme=%s upstream=%s(%s) vlm=%s chat=%s\n",
		version, c.Proxy.Port, s.Name, s.Text.URL, s.Text.Protocol, vlmSummary(s), chatSummary(s))
	log.Printf("llm-proxy routes | %s\n", routeSummary(s))
	if adminToken() == "" {
		log.Printf("admin page disabled: set [admin] token (or LLM_PROXY_ADMIN_TOKEN) to enable it\n")
	} else {
		log.Printf("admin page enabled at http://<host>:%d/admin\n", c.Proxy.Port)
	}
	log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", c.Proxy.Port), nil))
}

func handleMessages(w http.ResponseWriter, r *http.Request) {
	startedAt := stats.now()

	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		http.Error(w, "read body failed", 500)
		return
	}

	var req map[string]interface{}
	json.Unmarshal(body, &req)

	model := ""
	if m, ok := req["model"].(string); ok {
		model = m
	}
	// One snapshot for the whole request: a config saved from the admin page
	// mid-flight must not apply to half of it.
	rc := snapshotConfig()

	// Routing strategy:
	//   - text-only requests go to the mapped text model (LLM)
	//   - image-carrying requests first send each image to the VLM for a
	//     description, replace the image blocks with text describing them, then
	//     route the now text-only request to the text model
	//   - if the VLM describe pass fails (upstream error / timeout), fall back to
	//     routing the original request to the VLM so the images are still handled
	// A scheme whose text upstream speaks the openai protocol leaves this Anthropic
	// pipeline entirely: the request is translated to OpenAI format, forwarded to
	// that upstream, and the reply is translated back into Anthropic framing for the
	// client. The image describe pass runs BEFORE the openai branch so image-carrying
	// requests are reduced to text first — a raw image translated to image_url is
	// rejected by text-only openai models ("model ... do not support image params").
	target := rc.routeTarget(model)
	newModel := target.Model
	// The scheme's single text upstream drives the request. There is no global
	// fallback: a process with no loaded scheme cannot serve anything, which
	// loadConfig already refuses at startup.
	textUp, haveText := rc.textUpstream()
	if !haveText {
		log.Printf("[RESP] no scheme loaded, cannot route %q\n", model)
		tracker := stats.beginReqAt(startedAt, model, newModel, protocolAnthropic)
		tracker.failure(catUpstream4xx, 0, "没有加载任何上游方案")
		respondUpstreamError(w, fmt.Errorf("no upstream scheme is loaded"))
		return
	}
	rc = rc.forUpstream(textUp)
	// The describe pass belongs to the scheme as a whole: one vision model, one
	// upstream serving it. vlmRC is bound to that upstream, so the describe calls
	// and the VLM fallbacks never borrow the text upstream's URL and key by
	// accident.
	rc.vlm = rc.scheme.VLM
	vlmRC := rc
	if v := rc.scheme.VLM; v != nil {
		// A [vlm] section with no upstream of its own inherits the scheme's text
		// upstream, which is read from the published scheme rather than frozen into
		// the resolved VLM at load — so a save that re-points the text URL moves the
		// describe calls with it.
		vlmUp := v.Upstream
		if rc.scheme.VLMInheritsText {
			vlmUp = textUp
		}
		vlmRC = rc.forUpstream(vlmUp)
	}
	vlmModel := rc.visionModel()
	// vlmFallback is set when the describe pass failed: the original (still
	// image-carrying) request must be routed to the VLM model on the upstream that
	// serves the describe pass. An openai text route in this state must NOT be sent
	// to the openai text model, or the raw image fails again with
	// "model ... do not support image params".
	vlmFallback := false
	// A route with SupportsImage=true (the upstream model natively handles image
	// input) skips the builtin VLM describe pass: the image-carrying request is
	// forwarded to the model as-is (image blocks intact; openai routes translate
	// them to image_url parts).
	if containsImage(req) && vlmModel != "" && !target.SupportsImage {
		if describeImages(req, vlmRC) {
			body, _ = json.Marshal(req)
		} else {
			// Describe failed partway (some images replaced, some not): restore the
			// original request and route the whole thing to the VLM so no image is lost.
			json.Unmarshal(body, &req)
			newModel = vlmModel
			vlmFallback = true
			stats.warn(model, vlmModel, vlmRC.up.Protocol, catVLMDescribeFailed,
				"VLM 图片描述失败，整个请求已回退路由到 VLM")
		}
	}
	// Only rewrite the body when the model actually changes. An alias the scheme
	// does not declare already carries the right name, so re-serializing there would
	// cost every request a decode/encode cycle for nothing.
	if newModel != "" && newModel != model {
		req["model"] = newModel
		body, _ = json.Marshal(req)
	}

	// A scheme whose text upstream speaks the OpenAI protocol leaves this pipeline
	// unless the describe pass failed, in which case the request must go to the
	// upstream the VLM lives on — in that upstream's own protocol, which may be
	// either one.
	gateway := textUp.Protocol
	if vlmFallback {
		gateway = vlmRC.up.Protocol
		rc = vlmRC
	}
	tracker := stats.beginReqAt(startedAt, model, newModel, gateway)

	if gateway == protocolOpenAI {
		// newModel, not target.Model: on the describe-failed fallback the request was
		// re-pointed at the VLM model, and translating it to the text model instead
		// would send an image to a model that was never meant to receive one.
		handleOpenAIRequest(w, r, req, newModel, tracker, rc)
		return
	}

	// Thinking is passed through transparently: the client's `thinking` param and
	// thinking blocks in history stay verbatim, preserving the upstream's
	// chain-of-thought context. The one exception is the pass-back contract below.
	if ensureThinkingPassBack(req) {
		body, _ = json.Marshal(req)
	}

	log.Printf("[%s] %s -> %s len=%d\n", time.Now().Format("15:04:05"), model, newModel, len(body))

	resp, err := doUpstreamRequest(body, r, rc)
	if err != nil {
		log.Printf("[RESP] error: %v\n", err)
		tracker.failure(classifyError(err), 0, err.Error())
		respondUpstreamError(w, err)
		return
	}

	// Fallback: if the text upstream rejects an image-carrying request that static
	// detection missed (400 "Model do not support image input"), retry once with the
	// VLM model. A route marked supports_image=true skips this too — the model is
	// declared image-capable, so a rejection is a config error worth surfacing.
	if resp.StatusCode == 400 && vlmModel != "" && newModel != vlmModel && !target.SupportsImage {
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(respBody), "do not support image") {
			log.Printf("[RETRY] image 400 -> vlm %s\n", vlmModel)
			req["model"] = vlmModel
			// The retry goes to the VLM, so it runs on the VLM upstream and is
			// accounted against the VLM model. When that upstream speaks openai the
			// request has to be translated, exactly as the openai text path does —
			// the anthropic body above is what this upstream just rejected.
			tracker.model = vlmModel
			rc = vlmRC
			if rc.up.Protocol == protocolOpenAI {
				handleOpenAIRequest(w, r, req, vlmModel, tracker, rc)
				return
			}
			body, _ = json.Marshal(req)
			resp, err = doUpstreamRequest(body, r, rc)
			if err != nil {
				log.Printf("[RESP] retry error: %v\n", err)
				tracker.failure(classifyError(err), 0, err.Error())
				respondUpstreamError(w, err)
				return
			}
		} else {
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
		}
	}

	// A thinking pass-back 400 that the pre-flight patch could not prevent is passed
	// through to the client unchanged. Retrying cannot help: the upstream's thinking
	// mode is a property of the model, not of the client's `thinking` param, so
	// stripping blocks or dropping the param leaves the rejection in place.
	defer resp.Body.Close()

	log.Printf("[RESP] status=%d\n", resp.StatusCode)

	if cat := classifyStatus(resp.StatusCode); cat != "" {
		tracker.failure(cat, resp.StatusCode, "上游返回 HTTP "+strconv.Itoa(resp.StatusCode))
	}

	// Empty response → error event for retry
	if resp.ContentLength == 0 {
		log.Printf("[RESP] empty body\n")
		tracker.failure(catEmptyResponse, 200, "上游返回空响应")
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"empty_response\",\"message\":\"upstream returned empty\"}}\n\n")
		return
	}

	// Copy headers, minus the framing headers: the body below is re-framed (the
	// SSE stream is rewritten, the usage block normalised), so the upstream's own
	// Content-Length describes a body the client will never see.
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	fw := &flushWriter{w: w, f: flusher}

	// Safety net: only SSE streams may be missing the closing message_stop frame.
	// Non-streaming JSON replies must pass through untouched, or the appended SSE
	// footer corrupts the body into invalid JSON ("API Error: Failed to parse JSON").
	isSSE := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	// Body reads are bounded: an upstream that accepts a request and then goes
	// silent would otherwise leave the client waiting forever. On a stall the
	// stream is terminated with an SSE error event (or the connection cut for
	// non-stream), never left hanging.
	respBody := newIdleReader(resp.Body, rc.bodyIdle())
	if isSSE {
		// Streaming response: normalize malformed thinking blocks while proxying.
		// If the upstream emits a `content_block_start` for a thinking block without a
		// `thinking` field (observed after empty-response retries), Claude Code writes
		// that `{type, signature}` block into its transcript and later crashes on
		// `.thinking.length`. Rewriting the field to an empty string keeps the block
		// valid without altering its content.
		var buf bytes.Buffer
		leak := newLeakRewriter(req)
		rewritten := newResponseRewriter(respBody, leak)
		totalBytes, err := io.Copy(io.MultiWriter(fw, &buf), rewritten)
		// Close the reader side unconditionally: on a client disconnect the copy
		// returns a write error while the rewriter goroutine is still blocked on
		// the pipe, and closing it is what lets that goroutine exit. Without this,
		// every aborted stream stranded one goroutine for the life of the process.
		rewritten.Close()
		if err != nil {
			log.Printf("[STREAM_END] error: %v\n", err)
			tracker.failure(classifyError(err), resp.StatusCode, err.Error())
			fmt.Fprintf(fw, "%s", sseErrorFrame("api_error", truncate(err.Error(), 300)))
			return
		}
		if !strings.Contains(buf.String(), "message_stop") {
			log.Printf("[STREAM_END] + safety_stop bytes=%d\n", totalBytes)
			fmt.Fprintf(fw, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		} else {
			log.Printf("[STREAM_END] ok bytes=%d\n", totalBytes)
		}
		// A gateway can report a failure as an event inside an HTTP 200 stream.
		// Counting that as a success would hide it from the dashboard.
		if msg, isErr := sseError(buf.Bytes()); isErr {
			log.Printf("[STREAM_END] upstream stream error: %s\n", truncate(msg, 200))
			tracker.failure(classifyError(fmt.Errorf("%w: %s", errUpstreamStream, msg)), resp.StatusCode, msg)
		} else {
			tracker.success(extractAnthropicUsage(buf.Bytes(), true))
		}
	} else {
		// The body is buffered so its trailing usage block can be read and its
		// counters normalised before the client sees them. The buffer is capped:
		// a reply larger than the cap is passed through byte-for-byte (the
		// buffered prefix, then the rest streamed straight from the upstream),
		// so an oversized body still reaches the client whole — only its token
		// accounting is lost.
		captured := newLimitedBuffer(maxNonStreamBuffer)
		if _, err := io.Copy(captured, io.LimitReader(respBody, int64(maxNonStreamBuffer))); err != nil {
			// Headers already committed; aborting the connection is the only option,
			// which still unblocks the client instead of leaving it hanging.
			log.Printf("[STREAM_END] error: %v\n", err)
			tracker.failure(classifyError(err), resp.StatusCode, err.Error())
			return
		}
		// Reading exactly the cap leaves respBody positioned right after it, so a
		// single extra byte answers the only question the pass-through branch needs:
		// did the reply fill the buffer, or overflow it? That byte has already been
		// consumed from respBody, so it is forwarded on rather than dropped — the
		// one-byte hole an off-by-one would otherwise punch in every oversized reply.
		var probe [1]byte
		probeN, err := io.ReadFull(respBody, probe[:])
		if err != nil && !errors.Is(err, io.EOF) {
			log.Printf("[STREAM_END] error: %v\n", err)
			tracker.failure(classifyError(err), resp.StatusCode, err.Error())
			return
		}
		if probeN > 0 {
			rest := io.MultiReader(bytes.NewReader(captured.Bytes()), bytes.NewReader(probe[:probeN]), respBody)
			if _, err := io.Copy(fw, rest); err != nil {
				log.Printf("[STREAM_END] write error: %v\n", err)
				return
			}
			// The reply was too large to inspect: the token counts are unknown, so
			// fall back to the request-side estimate rather than reporting zero.
			tracker.success(tokenUsage{Input: estimateTokens(string(body))})
		} else {
			// A reply the upstream marked "openai" carries OpenAI's prompt_tokens
			// in input_tokens, cached tokens counted inside; normalise it exactly
			// as the streaming path does, so a client that sums the counters gets
			// the same prompt size and hit rate either way. The stats then read the
			// normalised bytes — the marker is gone, so freshInput does not subtract
			// the cached count a second time.
			//
			// An unmarked reply is passed through byte-for-byte: rebuilding it
			// through a map would reorder its keys, and a body the proxy has no
			// business rewriting should reach the client exactly as it arrived.
			out := captured.Bytes()
			if rewritten, ok := normalizeAnthropicUsageBody(out); ok {
				out = rewritten
			}
			if _, err := fw.Write(out); err != nil {
				log.Printf("[STREAM_END] write error: %v\n", err)
				return
			}
			tracker.success(extractAnthropicUsage(out, false))
		}
		log.Printf("[STREAM_END] ok bytes=non-stream\n")
	}
}

// isHopByHopHeader reports whether an upstream response header describes how that
// upstream connection framed its body rather than what the body means.
//
// Such a header must never be copied onto the downstream reply, because the proxy
// re-frames the body it forwards: it rewrites the SSE event stream, normalises the
// usage block (which shortens a JSON reply), wraps a non-streaming reply into SSE,
// or appends a missing message_stop. A forwarded Content-Length then describes the
// upstream's body, not the one the client is about to read.
//
// Any upstream that declares a Content-Length (ordinary HTTP/1.1) triggers it:
// copying that header onto a rewritten stream makes net/http reject the later
// writes ("wrote more than the declared Content-Length"), so the client gets a
// 200 with a truncated or empty body. The two live gateways currently frame
// their replies with HTTP/2 / chunked and so do not trip it.
func isHopByHopHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Content-Length", "Transfer-Encoding", "Connection", "Keep-Alive",
		"Proxy-Connection", "Upgrade", "Te", "Trailer":
		return true
	}
	return false
}

// copyUpstreamHeaders forwards an upstream reply's headers onto the client
// response, minus the framing headers net/http has to decide for itself (see
// isHopByHopHeader).
func copyUpstreamHeaders(dst, src http.Header) {
	for k, vv := range src {
		if isHopByHopHeader(k) {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// respondUpstreamError writes a 502 derived from an upstream failure in the
// Anthropic error shape, so clients surface a parseable error instead of an
// opaque text body.
func respondUpstreamError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(502)
	w.Write(anthropicErrorEnvelope("api_error", truncate(err.Error(), 300)))
}

// ensureThinkingPassBack makes the request satisfy the upstream's pass-back
// contract on the Anthropic gateway. The upstream runs thinking mode at the model
// level — the client's `thinking` param does not switch it off — and rejects a
// history whose assistant tool_use turns carry no thinking block:
//
//	The `content[].thinking` in the thinking mode must be passed back to the API.
//
// Claude Code holds no thinking block for a turn the upstream answered without
// one, so it has none to replay. The upstream emits such turns itself — calling it
// directly, a tool-forcing request whose reply is a tool_use block came back
// without a thinking block 2 times in 6 — so a correct client cannot satisfy the
// contract by passing back what it received. Injecting the empty placeholder the
// upstream accepts replaces the rejection with a normal reply.
//
// Measured against the live gateway, replayed verbatim, a history whose assistant
// turns all lack a thinking block is rejected 25-30% of the time, while one
// carrying a thinking block on ANY turn passes every time — which turn holds it
// does not matter. Every bare tool_use turn is patched rather than only the last
// one because that satisfies the contract under either reading of the upstream's
// check (anywhere in the history, or per turn) at no observed cost. Reports
// whether the request was modified.
func ensureThinkingPassBack(req map[string]interface{}) bool {
	msgs, ok := req["messages"].([]interface{})
	if !ok {
		return false
	}
	changed := false
	for _, raw := range msgs {
		msg, ok := raw.(map[string]interface{})
		if !ok || msg["role"] != "assistant" {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok || hasContentBlockOfType(content, "thinking") || !hasContentBlockOfType(content, "tool_use") {
			continue
		}
		msg["content"] = append([]interface{}{map[string]interface{}{
			"type":      "thinking",
			"thinking":  "",
			"signature": "",
		}}, content...)
		changed = true
	}
	return changed
}

// hasContentBlockOfType reports whether an Anthropic content block array holds a
// block of the given type.
func hasContentBlockOfType(content []interface{}, want string) bool {
	for _, raw := range content {
		if b, ok := raw.(map[string]interface{}); ok && b["type"] == want {
			return true
		}
	}
	return false
}

// vlmSummary describes the scheme's describe pass for the startup log.
func vlmSummary(s *Scheme) string {
	if s.VLM == nil {
		return "off"
	}
	return s.VLM.Model + "@" + s.VLM.Upstream.Name
}

// chatSummary describes the chat passthrough upstream for the startup log.
func chatSummary(s *Scheme) string {
	if s.Chat.Name == "" {
		return "off"
	}
	return s.Chat.Name
}

// routeSummary lists the scheme's declared model mappings for the startup log, so
// an operator can see at a glance which aliases this scheme actually maps.
func routeSummary(s *Scheme) string {
	aliases := make([]string, 0, len(s.Routes))
	for alias := range s.Routes {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	if len(aliases) == 0 {
		return "(no declared routes; model names pass through)"
	}
	parts := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		parts = append(parts, alias+"->"+s.Routes[alias].Model)
	}
	return strings.Join(parts, " ")
}

// newThinkingNormalizingReader wraps an SSE stream and rewrites malformed thinking
// blocks. If a `content_block_start` event carries a thinking block whose `thinking`
// field is missing or not a string, the field is set to an empty string before the
// event is forwarded. Upstreams (DeepSeek-family via sophnet) have been observed to
// emit `{"type":"thinking","signature":...}` after empty-response retries; Claude
// Code persists such a block verbatim and later crashes reading `.thinking.length`.
// Normalizing at the proxy keeps the block structurally valid without altering text.
func newThinkingNormalizingReader(r io.Reader) io.Reader {
	return newResponseRewriter(r, nil)
}

func newResponseRewriter(r io.Reader, lr *leakRewriter) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		var event string
		var data strings.Builder
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				// End of a SSE event block: emit the (possibly normalized) event.
				if !emitEvent(pw, event, data.String(), lr) {
					// The consumer is gone (client disconnected, or the copy
					// aborted on a write error). Every later write would fail the
					// same way, so stop instead of draining the whole upstream
					// stream into a closed pipe.
					return
				}
				event = ""
				data.Reset()
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "event:") {
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				continue
			}
			if strings.HasPrefix(line, "data:") {
				d := strings.TrimPrefix(line, "data:")
				if d != "" && d[0] == ' ' {
					d = d[1:]
				}
				if data.Len() > 0 {
					data.WriteString("\n")
				}
				data.WriteString(d)
			}
		}
		if event != "" || data.Len() > 0 {
			emitEvent(pw, event, data.String(), lr)
		}
		pw.CloseWithError(sc.Err())
	}()
	return pr
}

// errTrackWriter remembers the first write error it saw, so a caller that
// cannot propagate errors through a chain of helpers (the SSE emitter writes
// through fmt.Fprintf, whose result the event writers ignore) can still learn
// whether the consumer is still there.
type errTrackWriter struct {
	w   io.Writer
	err error
}

func (e *errTrackWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	if err != nil {
		e.err = err
	}
	return n, err
}

// emitEvent writes one normalized SSE event block to pw. It rewrites the JSON payload
// of `content_block_start` events whose content_block is a thinking block missing a
// string `thinking` field. The rewritten payload keeps its full envelope (`type`,
// `index`, ...) with only the nested content_block changed — replacing the whole
// payload with just the content_block would leave the event unparseable to Claude
// Code, which then renders the thinking_delta content as body text.
//
// ok is false when the write failed, which means the consumer is gone and the
// producing goroutine should stop rather than keep draining the upstream.
func emitEvent(pw *io.PipeWriter, event, data string, lr *leakRewriter) (ok bool) {
	out := data
	if event == "content_block_start" && data != "" {
		var ev struct {
			Type         string          `json:"type"`
			ContentBlock json.RawMessage `json:"content_block"`
		}
		if json.Unmarshal([]byte(data), &ev) == nil && ev.Type == "content_block_start" {
			if normalized, ok := normalizeThinkingBlock(ev.ContentBlock); ok {
				var full map[string]interface{}
				var cb map[string]interface{}
				if json.Unmarshal([]byte(data), &full) == nil && json.Unmarshal(normalized, &cb) == nil {
					full["content_block"] = cb
					if rebuilt, err := json.Marshal(full); err == nil {
						out = string(rebuilt)
					}
				}
			}
		}
	}
	// A pipe has no buffer: the write blocks until the reader consumes it, and
	// returns io.ErrClosedPipe once the reader is gone. Tracking the error here is
	// what lets the goroutine notice a disconnected client.
	tracked := &errTrackWriter{w: pw}
	if lr != nil {
		lr.process(tracked, event, out)
	} else {
		fmt.Fprintf(tracked, "event: %s\ndata: %s\n\n", event, out)
	}
	return tracked.err == nil
}

// normalizeThinkingBlock returns a rewritten content_block JSON with guaranteed
// string `thinking` and `signature` fields when the block is a thinking block whose
// `thinking` field is missing (or not a string). ok is false when no rewrite is needed.
//
// Pinning ONLY `thinking` to "" is not enough: Claude Code validates the thinking
// block's signature cryptographically (anti-tamper). DeepSeek's malformed blocks carry
// a fake non-Anthropic signature, so an empty `thinking` next to that signature fails
// verification and surfaces as "Invalid signature in thinking block" / "thinking blocks
// cannot be modified". Clearing BOTH fields yields the canonical thinking-block-start
// shape (`{thinking:"", signature:""}`) that every legitimate stream begins with, which
// Claude Code accepts without validation errors; nothing is stripped and no content is
// lost (the malformed block carried no thinking text anyway).
func normalizeThinkingBlock(raw json.RawMessage) ([]byte, bool) {
	var block map[string]interface{}
	if json.Unmarshal(raw, &block) != nil {
		return nil, false
	}
	if t, _ := block["type"].(string); t != "thinking" {
		return nil, false
	}
	if s, isStr := block["thinking"].(string); isStr {
		_ = s
		return nil, false
	}
	// thinking field missing, null, or a non-string value → pin both fields to empty.
	block["thinking"] = ""
	block["signature"] = ""
	out, err := json.Marshal(block)
	if err != nil {
		return nil, false
	}
	return out, true
}

// doUpstreamRequest forwards the (already model-routed) body to the Anthropic
// upstream and returns the response, retrying transient failures. Reused for
// the initial attempt and the VLM image-fallback retry.
func doUpstreamRequest(body []byte, r *http.Request, rc reqConfig) (*http.Response, error) {
	headers := map[string]string{
		"Content-Type":      "application/json",
		"x-api-key":         rc.apiKey(),
		"anthropic-version": "2023-06-01",
		"Accept":            "application/json",
	}
	if beta := r.Header.Get("anthropic-beta"); beta != "" {
		headers["anthropic-beta"] = beta
	}
	return postUpstream(r.Context(), rc.anthropicMessagesURL(), body, headers, rc)
}

// containsImage reports whether any message in the request carries an image block
// (Anthropic "image" or OpenAI "image_url"), which text-only upstreams reject.
// The scan recurses into nested content (tool results, arrays) because Claude Code
// routinely wraps screenshots inside tool_result blocks.
func containsImage(req map[string]interface{}) bool {
	messages, ok := req["messages"].([]interface{})
	if !ok {
		return false
	}
	for _, m := range messages {
		msg, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		if contentHasImage(msg["content"]) {
			return true
		}
	}
	return false
}

func contentHasImage(v interface{}) bool {
	switch c := v.(type) {
	case string:
		return false
	case []interface{}:
		for _, item := range c {
			if blockHasImage(item) {
				return true
			}
		}
	}
	return false
}

// describeImages replaces every image in the request with a VLM description. Each
// image is described with the local context of the message carrying it (role,
// sibling text, tool call that produced it), so the description tracks what the
// conversation is asking instead of being a generic caption. Returns false when
// the describe pass fails (e.g. upstream unavailable), in which case the caller
// falls back to routing the unmodified request to the VLM model.
func describeImages(req map[string]interface{}, rc reqConfig) bool {
	messages, hasMessages := req["messages"].([]interface{})
	if !hasMessages {
		return true
	}
	toolUses := indexToolUses(messages)
	ok := true
	for _, m := range messages {
		msg, isMap := m.(map[string]interface{})
		if !isMap {
			continue
		}
		ctx := messageContext(msg, toolUses)
		if !describeContent(msg["content"], ctx, rc) {
			ok = false
		}
	}
	return ok
}

func describeContent(v interface{}, ctx string, rc reqConfig) bool {
	switch c := v.(type) {
	case string:
		return true
	case []interface{}:
		for i, item := range c {
			if !describeBlock(item, ctx, rc) {
				return false
			}
			if b, isMap := item.(map[string]interface{}); isMap && isImageBlock(b) {
				block, ok := imageDescriptionBlock(b, ctx, rc)
				if !ok {
					return false
				}
				c[i] = block
			}
		}
		return true
	}
	return true
}

func describeBlock(v interface{}, ctx string, rc reqConfig) bool {
	switch b := v.(type) {
	case map[string]interface{}:
		if isImageBlock(b) {
			return true
		}
		return describeContent(b["content"], ctx, rc)
	case []interface{}:
		return describeContent(b, ctx, rc)
	}
	return true
}

// toolUseInfo holds the identifying fields of an assistant tool_use block so an
// image inside the matching tool_result can be described with the tool context.
type toolUseInfo struct {
	name  string
	input string
}

// indexToolUses scans all messages for assistant tool_use blocks and maps each
// tool_use_id to its name and input, so tool_result images are described with
// the tool that produced them.
func indexToolUses(messages []interface{}) map[string]toolUseInfo {
	idx := make(map[string]toolUseInfo)
	for _, m := range messages {
		msg, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		collectToolUses(msg["content"], idx)
	}
	return idx
}

func collectToolUses(v interface{}, idx map[string]toolUseInfo) {
	switch c := v.(type) {
	case map[string]interface{}:
		if c["type"] == "tool_use" {
			if id, ok := c["id"].(string); ok && id != "" {
				name, _ := c["name"].(string)
				idx[id] = toolUseInfo{name: name, input: jsonString(c["input"])}
			}
		}
		collectToolUses(c["content"], idx)
	case []interface{}:
		for _, item := range c {
			collectToolUses(item, idx)
		}
	}
}

// maxImageCtxLen bounds how much message context is embedded in the VLM prompt.
// The description cache key still covers the full (untruncated) context, so the
// truncation only caps prompt size, never cache correctness.
const maxImageCtxLen = 2000

// messageContext builds the local context of the message carrying an image: the
// role, sibling text blocks, tool_use calls, and tool_result text (with the
// resolved tool name/input). The full string is used for the cache key; the VLM
// prompt receives a truncated copy.
func messageContext(msg map[string]interface{}, toolUses map[string]toolUseInfo) string {
	parts := make([]string, 0, 4)
	if role, ok := msg["role"].(string); ok && role != "" {
		parts = append(parts, "角色："+role)
	}
	collectMessageParts(msg["content"], toolUses, &parts)
	return strings.Join(parts, "\n")
}

func collectMessageParts(v interface{}, toolUses map[string]toolUseInfo, parts *[]string) {
	switch c := v.(type) {
	case map[string]interface{}:
		switch c["type"] {
		case "text":
			if s, ok := c["text"].(string); ok && s != "" {
				*parts = append(*parts, "文本："+truncate(s, 1000))
			}
		case "tool_use":
			name, _ := c["name"].(string)
			if name != "" {
				*parts = append(*parts, "工具调用 "+name+"："+jsonString(c["input"]))
			}
		case "tool_result":
			var sb strings.Builder
			sb.WriteString("工具结果")
			if id, ok := c["tool_use_id"].(string); ok && id != "" {
				sb.WriteString("(" + id + ")")
				if info, ok := toolUses[id]; ok {
					sb.WriteString("[工具 " + info.name + "：" + info.input + "]")
				}
			}
			var inner []string
			collectMessageParts(c["content"], toolUses, &inner)
			if len(inner) > 0 {
				sb.WriteString("：")
				sb.WriteString(strings.Join(inner, "；"))
			}
			*parts = append(*parts, sb.String())
		}
	case []interface{}:
		for _, item := range c {
			collectMessageParts(item, toolUses, parts)
		}
	case string:
		if c != "" {
			*parts = append(*parts, "文本："+truncate(c, 1000))
		}
	}
}

// jsonString renders a tool_use input as compact JSON, truncated to bound the
// context sent to the VLM. Truncating is safe here and nowhere else: the result
// only ever goes into a log line or a VLM prompt, never onto a wire format a
// client parses.
func jsonString(v interface{}) string {
	return truncate(jsonStringExact(v), 500)
}

// jsonStringExact renders a value as compact JSON with nothing cut off. Anything
// that travels as JSON on a wire format — an OpenAI tool call's `arguments`, an
// Anthropic `input_json_delta` — must use this: a truncated JSON document is
// invalid, so the receiver either fails to parse the call or rejects the whole
// request.
func jsonStringExact(v interface{}) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func isImageBlock(b map[string]interface{}) bool {
	switch b["type"] {
	case "image", "image_url":
		return true
	}
	return false
}

// imageDescriptionBlock asks the VLM to describe the image (with the message
// context) and returns a text block carrying that description. ok is false when
// the describe call failed, signalling the caller to fall back to VLM routing
// instead of losing the image.
func imageDescriptionBlock(b map[string]interface{}, ctx string, rc reqConfig) (block map[string]interface{}, ok bool) {
	desc, ok := describeImageWithVLM(b, ctx, rc)
	if !ok {
		return nil, false
	}
	return map[string]interface{}{
		"type": "text",
		"text": fmt.Sprintf("这里有一个 image，其内容如下：%s", desc),
	}, true
}

// imageBlockFromDataURL converts a `data:<media_type>;base64,<data>` URL into an
// Anthropic image block. Returns nil if the URL is not a base64 data URL.
func imageBlockFromDataURL(url string) map[string]interface{} {
	i := strings.Index(url, ",")
	if i < 0 {
		return nil
	}
	meta := strings.TrimPrefix(url[:i], "data:")
	parts := strings.Split(meta, ";")
	mediaType := ""
	for _, p := range parts {
		if strings.HasPrefix(p, "image/") {
			mediaType = p
			break
		}
	}
	if mediaType == "" {
		return nil
	}
	return map[string]interface{}{
		"type": "image",
		"source": map[string]interface{}{
			"type":       "base64",
			"media_type": mediaType,
			"data":       url[i+1:],
		},
	}
}

// extractTextFromResponse concatenates the top-level text blocks from a
// non-streaming Anthropic /v1/messages response.
func extractTextFromResponse(respBody []byte) string {
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return ""
	}
	var sb strings.Builder
	for _, c := range resp.Content {
		if c.Type == "text" {
			sb.WriteString(c.Text)
		}
	}
	return sb.String()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func blockHasImage(v interface{}) bool {
	switch b := v.(type) {
	case map[string]interface{}:
		switch b["type"] {
		case "image", "image_url":
			return true
		}
		// Recurse into wrapped content (e.g. tool_result.content, nested arrays).
		return contentHasImage(b["content"])
	case []interface{}:
		for _, item := range b {
			if blockHasImage(item) {
				return true
			}
		}
	}
	return false
}

// imageDescCache memoizes VLM descriptions keyed by the hash of the image bytes.
// Conversation history is resent in full on every request, so without this cache a
// screenshot that appears in the history is re-described on every agent turn — the
// same image would trigger a VLM call N times. The cache is capped at 20MB of
// combined payload + description bytes to bound process memory.
type imageDescCache struct {
	mu      sync.Mutex
	max     int
	size    int
	entries map[string]*imgCacheEntry
	head    *imgCacheEntry
	tail    *imgCacheEntry
}

type imgCacheEntry struct {
	key  string
	desc string
	size int
	prev *imgCacheEntry
	next *imgCacheEntry
}

var descCache = &imageDescCache{
	max:     20 * 1024 * 1024,
	entries: map[string]*imgCacheEntry{},
}

// resetImageDescCacheForTests clears the cache. Tests share the global cache, so a
// cached description from one test would mask the VLM call in another.
func resetImageDescCacheForTests() {
	descCache.mu.Lock()
	defer descCache.mu.Unlock()
	descCache.entries = map[string]*imgCacheEntry{}
	descCache.size = 0
	descCache.head = nil
	descCache.tail = nil
}

// get returns the cached description for key, or "" on miss.
func (c *imageDescCache) get(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return ""
	}
	c.moveToFrontLocked(e)
	return e.desc
}

// moveToFrontLocked promotes e to the head of the LRU list. Caller holds the lock.
func (c *imageDescCache) moveToFrontLocked(e *imgCacheEntry) {
	if e == c.head {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	}
	if e == c.tail {
		c.tail = e.prev
	}
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	}
	c.head = e
	if c.tail == nil {
		c.tail = e
	}
}

// put stores desc under key, evicting least-recently-used entries while total size
// exceeds the cap.
func (c *imageDescCache) put(key, desc string, size int) {
	if size > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		e = &imgCacheEntry{key: key}
		c.entries[key] = e
	}
	// Adjust the total before overwriting e.size: reading it back after the
	// assignment would subtract the new size instead of the old one, leaving
	// c.size unchanged and the cap silently unenforced. Re-describing a cached
	// image is the normal path (the same image with new context), so the
	// accounting error compounds on its own.
	c.size += size - e.size
	e.desc = desc
	e.size = size
	// Refresh the entry's LRU position: it was just used.
	c.moveToFrontLocked(e)
	c.evictLocked()
}

// evictLocked drops least-recently-used entries until the total is back under
// the cap. Caller holds the lock. A newly written entry is at the head, so it is
// never the one evicted first.
func (c *imageDescCache) evictLocked() {
	for c.size > c.max && c.tail != nil && c.tail != c.head {
		c.removeLocked(c.tail)
	}
}

// removeLocked drops e from the LRU list and the map. Caller holds the lock.
func (c *imageDescCache) removeLocked(e *imgCacheEntry) {
	delete(c.entries, e.key)
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	}
	if c.head == e {
		c.head = e.next
	}
	if c.tail == e {
		c.tail = e.prev
	}
	c.size -= e.size
}

func (c *imageDescCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// imageCacheKey returns a stable cache key for an image block plus its message
// context: the sha256 of the encoded image payload and the context. Descriptions
// depend on the surrounding context, so two uses of the same image in different
// contexts must not share a description. Remote image_urls (non-data URLs) have
// no payload to hash, so they always miss and go to the VLM.
func imageCacheKey(block map[string]interface{}, ctx string) (string, bool) {
	img := block
	if b, ok := block["type"].(string); ok && b == "image_url" {
		if u, ok := block["image_url"].(map[string]interface{}); ok {
			if url, ok := u["url"].(string); ok && strings.HasPrefix(url, "data:") {
				if anthro := imageBlockFromDataURL(url); anthro != nil {
					img = anthro
				} else {
					return "", false
				}
			} else {
				return "", false
			}
		} else {
			return "", false
		}
	}

	src, ok := img["source"].(map[string]interface{})
	if !ok {
		return "", false
	}
	data, ok := src["data"].(string)
	if !ok || data == "" {
		return "", false
	}
	h := sha256.Sum256([]byte(data + "\x00" + ctx))
	return hex.EncodeToString(h[:]), true
}

// describeImageWithVLM calls the VLM model with the single image block plus the
// message context and returns the model's description. The result is memoized by
// image content hash AND context so repeated turns that resend the same image with
// the same context reuse the description instead of re-calling VLM.
func describeImageWithVLM(block map[string]interface{}, ctx string, rc reqConfig) (string, bool) {
	img := block
	// OpenAI-style image_url with a data URL must be converted to an Anthropic
	// image block, or the upstream rejects it. Non-data image_urls (remote URLs)
	// are passed through as-is.
	if b, ok := block["type"].(string); ok && b == "image_url" {
		if u, ok := block["image_url"].(map[string]interface{}); ok {
			if url, ok := u["url"].(string); ok && strings.HasPrefix(url, "data:") {
				if anthro := imageBlockFromDataURL(url); anthro != nil {
					img = anthro
				}
			}
		}
	}

	// Cache lookup before any network call. The key covers image bytes + context,
	// so the same image in a different context never reuses a stale description.
	if key, ok := imageCacheKey(block, ctx); ok {
		if desc := descCache.get(key); desc != "" {
			log.Printf("[VLM] cached image description hit len=%d\n", len(desc))
			return desc, true
		}
	}

	prompt := "请详细描述这张图片的内容。"
	if ctx != "" {
		prompt = fmt.Sprintf("请结合以下消息上下文，详细描述这张图片的内容，重点关注与上下文相关的细节。\n\n消息上下文：\n%s", truncate(ctx, maxImageCtxLen))
	}

	// The describe call is framed for whichever protocol the serving upstream
	// speaks. A scheme can point [vlm] at its own text gateway — including an openai
	// one — so the request shape, the auth header and the reply parser all follow
	// that upstream rather than being assumed to be anthropic.
	var body []byte
	var url string
	var headers map[string]string
	if rc.up.Protocol == protocolOpenAI {
		var err error
		body, err = json.Marshal(describeOpenAIRequest(img, prompt, rc))
		if err != nil {
			return "", false
		}
		url = rc.openAICompletionsURL()
		headers = map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + rc.apiKey(),
			"Accept":        "application/json",
		}
	} else {
		var err error
		body, err = json.Marshal(describeAnthropicRequest(img, prompt, rc))
		if err != nil {
			return "", false
		}
		url = rc.anthropicMessagesURL()
		headers = map[string]string{
			"Content-Type":      "application/json",
			"x-api-key":         rc.apiKey(),
			"anthropic-version": "2023-06-01",
			"Accept":            "application/json",
		}
	}

	// One attempt, no retry: the describe pass already has a fallback (route the
	// whole request to the VLM), so retrying here would just delay it.
	httpReq, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := rc.httpClient().Do(httpReq)
	if err != nil {
		log.Printf("[VLM] describe error: %v\n", err)
		return "", false
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		log.Printf("[VLM] describe status=%d body=%s\n", resp.StatusCode, truncate(string(respBody), 200))
		return "", false
	}

	desc := ""
	if rc.up.Protocol == protocolOpenAI {
		desc = extractOpenAIChatText(respBody)
	} else {
		desc = extractTextFromResponse(respBody)
	}
	if desc == "" {
		log.Printf("[VLM] describe returned empty text\n")
		return "", false
	}
	// Memoize the description so the same image in the same context in a later
	// turn does not re-call VLM.
	if key, ok := imageCacheKey(block, ctx); ok {
		// Entry size: hashed payload + context length + description length.
		entrySize := len(key) + len(ctx) + len(desc)
		descCache.put(key, desc, entrySize)
		log.Printf("[VLM] described image: %s\n", truncate(desc, 200))
	} else {
		log.Printf("[VLM] described image (uncacheable): %s\n", truncate(desc, 200))
	}
	return desc, true
}

// describeAnthropicRequest builds the image-description call for an anthropic
// upstream: one user message carrying the image block and the prompt.
func describeAnthropicRequest(img map[string]interface{}, prompt string, rc reqConfig) map[string]interface{} {
	return map[string]interface{}{
		"model":      rc.visionModel(),
		"max_tokens": rc.visionMaxTokens(),
		"messages": []interface{}{
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					img,
					map[string]interface{}{"type": "text", "text": prompt},
				},
			},
		},
	}
}

// describeOpenAIRequest builds the same call for an openai upstream. The image
// arrives as an Anthropic block, so it is converted to an image_url part first; a
// block that cannot be converted (an unrecognized source) is dropped and the model
// is asked to describe from the context alone rather than sent a malformed part.
//
// max_tokens and the OpenAI field name differ: this endpoint calls it
// max_tokens too, but the reply shape does not, which is why the parser is chosen
// alongside the request.
func describeOpenAIRequest(img map[string]interface{}, prompt string, rc reqConfig) map[string]interface{} {
	content := []interface{}{map[string]interface{}{"type": "text", "text": prompt}}
	if part := imageBlockToOpenAIPart(img); part != nil {
		content = []interface{}{
			map[string]interface{}{"type": "text", "text": prompt},
			part,
		}
	}
	return map[string]interface{}{
		"model":      rc.visionModel(),
		"max_tokens": rc.visionMaxTokens(),
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": content},
		},
	}
}

// imageBlockToOpenAIPart converts whichever image shape the request carried into an
// OpenAI image_url part. A block that is already image_url passes its URL through;
// an Anthropic image block is converted from its source.
func imageBlockToOpenAIPart(block map[string]interface{}) interface{} {
	if t, _ := block["type"].(string); t == "image_url" {
		if u, ok := block["image_url"].(map[string]interface{}); ok {
			if url, ok := u["url"].(string); ok && url != "" {
				return map[string]interface{}{
					"type":      "image_url",
					"image_url": map[string]interface{}{"url": url},
				}
			}
		}
		return nil
	}
	return imageToOpenAIPart(block)
}

// extractOpenAIChatText pulls the assistant text out of a non-streaming
// chat-completions reply.
func extractOpenAIChatText(respBody []byte) string {
	var resp struct {
		Choices []struct {
			Message struct {
				Content interface{} `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return ""
	}
	if len(resp.Choices) == 0 {
		return ""
	}
	switch c := resp.Choices[0].Message.Content.(type) {
	case string:
		return c
	case []interface{}:
		// Some gateways return the content as parts even without streaming.
		var sb strings.Builder
		for _, part := range c {
			if m, ok := part.(map[string]interface{}); ok {
				if s, ok := m["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
		return sb.String()
	}
	return ""
}

// anthropicToOpenAIRequest translates an Anthropic /v1/messages request into an
// OpenAI /v1/chat/completions request. Images become image_url parts;
// tool_use/tool_result become tool_calls / role=tool messages.
//
// Claude Code's effort tier arrives as `output_config.effort` and is carried
// over as `reasoning_effort` (see mapEffortToReasoningEffort). The `thinking`
// block keeps its previous behaviour and is still dropped; the OpenAI gateway has
// no portable equivalent, and the effort tier now travels as its own field.
func anthropicToOpenAIRequest(req map[string]interface{}, openAIModel string) map[string]interface{} {
	out := map[string]interface{}{"model": openAIModel}

	var messages []interface{}
	switch sys := req["system"].(type) {
	case string:
		if sys != "" {
			messages = append(messages, map[string]interface{}{"role": "system", "content": sys})
		}
	case []interface{}:
		if text := anthropicTextFromBlocks(sys); text != "" {
			messages = append(messages, map[string]interface{}{"role": "system", "content": text})
		}
	}
	if msgs, ok := req["messages"].([]interface{}); ok {
		for _, m := range msgs {
			messages = append(messages, convertAnthropicMessage(m)...)
		}
	}
	ensureReasoningPassBack(messages)
	out["messages"] = messages

	for _, k := range []string{"max_tokens", "temperature", "top_p", "stream", "user", "metadata"} {
		if v, ok := req[k]; ok {
			out[k] = v
		}
	}
	if stop, ok := req["stop_sequences"]; ok {
		out["stop"] = stop
	}
	if tools, ok := req["tools"].([]interface{}); ok {
		out["tools"] = convertTools(tools)
	}
	if tc, ok := req["tool_choice"]; ok {
		if c := convertToolChoice(tc); c != nil {
			out["tool_choice"] = c
		}
	}
	if eff, ok := mapEffortToReasoningEffort(req["output_config"]); ok {
		out["reasoning_effort"] = eff
	}
	return out
}

// reasoningEffortValues is the set the upstream accepts for reasoning_effort,
// in escalation order. Anything outside it is answered with HTTP 400
//
//	'reasoning_effort' must be one of: 'none', 'minimal', 'low', 'medium', 'high', 'xhigh'
//
// (verified against the live endpoint), so an unrecognized value must never be
// forwarded verbatim.
var reasoningEffortValues = map[string]bool{
	"none": true, "minimal": true, "low": true,
	"medium": true, "high": true, "xhigh": true,
}

// mapEffortToReasoningEffort translates Claude Code's `output_config.effort`
// into the OpenAI gateway's `reasoning_effort`.
//
// The two vocabularies nearly coincide, but not completely: Claude Code's top
// tier is "max", which the upstream rejects outright. It is clamped to "xhigh",
// the highest value the deployment accepts, rather than dropped — silently
// sending no effort at all would make the top two tiers indistinguishable,
// which is exactly the bug this function exists to fix.
//
// An absent or unrecognized effort yields ok=false so the caller leaves the
// field off entirely (the upstream's own default behaviour).
func mapEffortToReasoningEffort(outputConfig interface{}) (string, bool) {
	oc, ok := outputConfig.(map[string]interface{})
	if !ok {
		return "", false
	}
	raw, ok := oc["effort"].(string)
	if !ok {
		return "", false
	}
	eff := strings.ToLower(strings.TrimSpace(raw))
	if eff == "max" {
		eff = "xhigh"
	}
	if !reasoningEffortValues[eff] {
		return "", false
	}
	return eff, true
}

// ensureReasoningPassBack mirrors ensureThinkingPassBack on the OpenAI gateway,
// where the field is named reasoning_content:
//
//	The `reasoning_content` in the thinking mode must be passed back to the API.
//
// Every assistant message carrying tool_calls needs it, not just the last one:
// the upstream rejects a history whose earlier tool_calls turns omit it just as
// it rejects the final turn (verified against the live endpoint, which answers
// 400 "the reasoning_content in the thinking mode must be passed back to the
// API" when only the last turn carries it).
//
// The rule is deliberately a function of the message alone, never of its
// position. The upstream caches on a token prefix, so a request only reuses the
// previous turn's cache while every already-sent message still serializes the
// same way. Patching the last assistant message only would mean a turn is sent
// with the field while it is last and without it once superseded — the prefix
// would then diverge at that message on every single turn, and the whole
// accumulated tail would be re-billed as a cache miss. This mirrors
// ensureThinkingPassBack on the Anthropic gateway, which likewise patches every
// qualifying turn.
//
// The Anthropic history being translated holds no OpenAI reasoning to replay
// (thinking blocks are not portable to this gateway, and the gateway's own
// streamed reasoning is not translated back into a thinking block), so the empty
// placeholder the upstream accepts is supplied here. Reports whether the request
// was modified.
func ensureReasoningPassBack(messages []interface{}) bool {
	changed := false
	for _, raw := range messages {
		msg, ok := raw.(map[string]interface{})
		if !ok || msg["role"] != "assistant" {
			continue
		}
		if _, has := msg["tool_calls"]; !has {
			continue
		}
		if _, has := msg["reasoning_content"]; has {
			continue
		}
		msg["reasoning_content"] = ""
		changed = true
	}
	return changed
}

// anthropicTextFromBlocks concatenates the text of an Anthropic content block
// array (used for the system field, which may be a string or text blocks).
func anthropicTextFromBlocks(blocks []interface{}) string {
	var sb strings.Builder
	for _, b := range blocks {
		if m, ok := b.(map[string]interface{}); ok {
			if t, _ := m["type"].(string); t == "text" {
				if s, ok := m["text"].(string); ok {
					sb.WriteString(s)
				}
			}
		}
	}
	return sb.String()
}

// convertAnthropicMessage translates one Anthropic message into OpenAI messages.
// A user message holding tool_result blocks yields one role=tool message per
// result, plus a remainder user message for the other content.
func convertAnthropicMessage(m interface{}) []interface{} {
	msg, ok := m.(map[string]interface{})
	if !ok {
		return nil
	}
	switch msg["role"] {
	case "user":
		return convertUserMessage(msg["content"])
	case "assistant":
		return []interface{}{convertAssistantMessage(msg)}
	}
	return nil
}

func convertUserMessage(content interface{}) []interface{} {
	var parts []interface{}
	var out []interface{}
	// Images nested in a tool_result cannot stay in the role=tool message: OpenAI's
	// chat schema carries text only there, and a gateway that relays the request
	// back into the Messages API rejects the whole call with "tool_result.content.0:
	// Input tag 'image_url' ...". They are collected here and re-homed on the user
	// message that follows the tool results, which every gateway accepts.
	var toolImages []interface{}
	switch c := content.(type) {
	case string:
		if c != "" {
			return []interface{}{map[string]interface{}{"role": "user", "content": c}}
		}
		return nil
	case []interface{}:
		for _, item := range c {
			b, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			switch b["type"] {
			case "tool_result":
				tool, images := convertToolResult(b)
				out = append(out, tool)
				toolImages = append(toolImages, images...)
			case "text":
				if s, ok := b["text"].(string); ok && s != "" {
					parts = append(parts, map[string]interface{}{"type": "text", "text": s})
				}
			case "image":
				if p := imageToOpenAIPart(b); p != nil {
					parts = append(parts, p)
				}
			case "thinking":
				// Anthropic-style thinking blocks are not portable to the
				// OpenAI gateway; stripped.
			}
		}
	}
	if len(toolImages) > 0 {
		// The marker keeps the model aware of where the image came from even when
		// the tool_result itself carried no text, so the user message is never an
		// unexplained picture.
		parts = append(parts, map[string]interface{}{
			"type": "text",
			"text": "工具结果中的图片如下：",
		})
		parts = append(parts, toolImages...)
	}
	if len(parts) > 0 {
		out = append(out, map[string]interface{}{"role": "user", "content": collapseContent(parts)})
	}
	return out
}

// collapseContent reduces a list of parts to a plain string when every part is
// text (the most broadly compatible shape), keeping the part array only when
// multimodal content is present.
func collapseContent(parts []interface{}) interface{} {
	allText := true
	for _, p := range parts {
		if b, ok := p.(map[string]interface{}); ok && b["type"] != "text" {
			allText = false
			break
		}
	}
	if !allText {
		return parts
	}
	var sb strings.Builder
	for _, p := range parts {
		if b, ok := p.(map[string]interface{}); ok {
			if s, ok := b["text"].(string); ok {
				sb.WriteString(s)
			}
		}
	}
	return sb.String()
}

// convertToolResult turns an Anthropic tool_result block into an OpenAI
// role=tool message. Images inside the result are returned separately: they cannot
// be part of the tool message, so the caller re-homes them on the user message
// that follows.
func convertToolResult(b map[string]interface{}) (map[string]interface{}, []interface{}) {
	id, _ := b["tool_use_id"].(string)
	content, images := convertToolResultContent(b["content"])
	return map[string]interface{}{
		"role":         "tool",
		"tool_call_id": id,
		"content":      content,
	}, images
}

// convertToolResultContent translates tool_result content (string or block array)
// into OpenAI tool-message content. Nested images are returned as image_url parts
// for the caller to place on a following user message instead of in the tool
// message itself.
func convertToolResultContent(v interface{}) (interface{}, []interface{}) {
	switch c := v.(type) {
	case string:
		return c, nil
	case []interface{}:
		var parts []interface{}
		var images []interface{}
		for _, item := range c {
			b, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			switch b["type"] {
			case "text":
				if s, ok := b["text"].(string); ok && s != "" {
					parts = append(parts, map[string]interface{}{"type": "text", "text": s})
				}
			case "image":
				if p := imageToOpenAIPart(b); p != nil {
					images = append(images, p)
				}
			case "image_url":
				if p := imageBlockToOpenAIPart(b); p != nil {
					images = append(images, p)
				}
			}
		}
		return collapseContent(parts), images
	}
	return "", nil
}

// convertAssistantMessage turns an Anthropic assistant message into an OpenAI
// assistant message: text blocks become content, tool_use blocks become
// tool_calls, thinking blocks are stripped.
func convertAssistantMessage(msg map[string]interface{}) map[string]interface{} {
	var textParts []string
	var toolCalls []interface{}
	hasTool := false
	if content, ok := msg["content"].([]interface{}); ok {
		for _, item := range content {
			b, _ := item.(map[string]interface{})
			if b == nil {
				continue
			}
			switch b["type"] {
			case "text":
				if s, ok := b["text"].(string); ok && s != "" {
					textParts = append(textParts, s)
				}
			case "tool_use":
				hasTool = true
				name, _ := b["name"].(string)
				id, _ := b["id"].(string)
				toolCalls = append(toolCalls, map[string]interface{}{
					"id":   id,
					"type": "function",
					"function": map[string]interface{}{
						"name": name,
						// Exact, never truncated: this string is the OpenAI
						// wire format's arguments field, and the upstream parses
						// it as JSON. A cut-off document makes the tool call
						// unparseable.
						"arguments": jsonStringExact(b["input"]),
					},
				})
			case "thinking":
				// stripped
			}
		}
	} else if s, ok := msg["content"].(string); ok {
		textParts = append(textParts, s)
	}
	out := map[string]interface{}{"role": "assistant"}
	out["content"] = strings.Join(textParts, "")
	if hasTool {
		out["tool_calls"] = toolCalls
	}
	return out
}

// imageToOpenAIPart converts an Anthropic image block to an OpenAI image_url
// part. Returns nil for unrecognized sources so the image is dropped instead of
// producing a malformed request.
func imageToOpenAIPart(b map[string]interface{}) interface{} {
	src, ok := b["source"].(map[string]interface{})
	if !ok {
		return nil
	}
	switch src["type"] {
	case "base64":
		media, _ := src["media_type"].(string)
		data, _ := src["data"].(string)
		if media == "" || data == "" {
			return nil
		}
		return map[string]interface{}{
			"type": "image_url",
			"image_url": map[string]interface{}{
				"url": "data:" + media + ";base64," + data,
			},
		}
	case "url":
		if u, ok := src["url"].(string); ok && u != "" {
			return map[string]interface{}{
				"type":      "image_url",
				"image_url": map[string]interface{}{"url": u},
			}
		}
	}
	return nil
}

// convertTools translates Anthropic tools ({name, description, input_schema})
// into OpenAI function tools ({type:"function", function:{...}}).
func convertTools(tools []interface{}) []interface{} {
	out := make([]interface{}, 0, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		fn := map[string]interface{}{}
		if name, ok := tm["name"].(string); ok {
			fn["name"] = name
		}
		if d, ok := tm["description"].(string); ok {
			fn["description"] = d
		}
		if schema, ok := tm["input_schema"]; ok {
			fn["parameters"] = schema
		}
		out = append(out, map[string]interface{}{"type": "function", "function": fn})
	}
	return out
}

// convertToolChoice maps an Anthropic tool_choice to the OpenAI form. Unknown
// shapes return nil so the gateway applies its default.
func convertToolChoice(v interface{}) interface{} {
	switch c := v.(type) {
	case string:
		if c != "" {
			return c
		}
	case map[string]interface{}:
		switch c["type"] {
		case "auto":
			return "auto"
		case "any":
			return "required"
		case "none":
			return "none"
		case "tool":
			if name, ok := c["name"].(string); ok && name != "" {
				return map[string]interface{}{
					"type":     "function",
					"function": map[string]interface{}{"name": name},
				}
			}
		}
	}
	return nil
}

// openAIResponseToAnthropic translates a non-streaming OpenAI chat completion
// into an Anthropic /v1/messages response.
func openAIResponseToAnthropic(body []byte) ([]byte, error) {
	var resp struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Content   interface{} `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			// Cached tokens sit inside prompt_tokens; the client needs them
			// broken out the same way the upstream reports them, or its own
			// cost accounting reads every cached token as fresh input.
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	content := []interface{}{}
	stopReason := "end_turn"
	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		stopReason = mapStreamStopReason(choice.FinishReason)
		appendAssistantContent(&content, choice.Message.Content)
		for _, tc := range choice.Message.ToolCalls {
			content = append(content, map[string]interface{}{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": parseArguments(tc.Function.Arguments),
			})
			stopReason = "tool_use"
		}
	}

	return json.Marshal(map[string]interface{}{
		"id":            "msg_" + randHex(8),
		"type":          "message",
		"role":          "assistant",
		"model":         resp.Model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]interface{}{
			"input_tokens":                freshPrompt(resp.Usage.PromptTokens, resp.Usage.PromptTokensDetails.CachedTokens),
			"output_tokens":               resp.Usage.CompletionTokens,
			"cache_read_input_tokens":     resp.Usage.PromptTokensDetails.CachedTokens,
			"cache_creation_input_tokens": 0,
		},
	})
}

// appendAssistantContent extends content with text/image blocks from an OpenAI
// assistant message's content field (string or parts array).
func appendAssistantContent(content *[]interface{}, v interface{}) {
	switch c := v.(type) {
	case string:
		if c != "" {
			*content = append(*content, map[string]interface{}{"type": "text", "text": c})
		}
	case []interface{}:
		for _, part := range c {
			b, ok := part.(map[string]interface{})
			if !ok {
				continue
			}
			switch b["type"] {
			case "text":
				if s, ok := b["text"].(string); ok && s != "" {
					*content = append(*content, map[string]interface{}{"type": "text", "text": s})
				}
			case "image_url":
				if u, ok := b["image_url"].(map[string]interface{}); ok {
					if url, ok := u["url"].(string); ok {
						if block := imageBlockFromDataURL(url); block != nil {
							*content = append(*content, block)
						}
					}
				}
			}
		}
	}
}

// parseArguments decodes an OpenAI tool-call arguments JSON string into the
// object Anthropic expects. A failure (or empty string) yields an empty object.
func parseArguments(s string) interface{} {
	if s == "" {
		return map[string]interface{}{}
	}
	var v interface{}
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	log.Printf("[translate] tool arguments not valid JSON, using empty input: %s\n", truncate(s, 120))
	return map[string]interface{}{}
}

// mapStreamStopReason maps an OpenAI finish_reason to the Anthropic stop_reason.
func mapStreamStopReason(r string) string {
	switch r {
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "end_turn"
	}
	return "end_turn"
}

// translateOpenAIError converts an upstream non-2xx body into the Anthropic
// error envelope so Claude Code can parse the failure.
func translateOpenAIError(status int, body []byte) []byte {
	var oerr struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &oerr)
	message := oerr.Error.Message
	if message == "" {
		message = strings.TrimSpace(truncate(string(body), 300))
	}
	if message == "" {
		message = "upstream error"
	}
	out, err := json.Marshal(map[string]interface{}{
		"type": "error",
		"error": map[string]interface{}{
			"type":    mapOpenAIErrorType(status, oerr.Error.Type),
			"message": message,
		},
	})
	if err != nil {
		return []byte(`{"type":"error","error":{"type":"api_error","message":"upstream error"}}`)
	}
	return out
}

// mapOpenAIErrorType chooses an Anthropic error type from the HTTP status,
// preferring the OpenAI error type when it is already one Claude Code
// recognizes (e.g. overloaded_error).
func mapOpenAIErrorType(status int, oaiType string) string {
	switch oaiType {
	case "overloaded_error", "rate_limit_error", "authentication_error", "permission_error":
		return oaiType
	}
	switch status {
	case 400:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 408:
		return "request_timeout"
	case 413:
		return "request_too_large"
	case 422:
		return "unprocessable_entity"
	case 429:
		return "rate_limit_error"
	}
	return "api_error"
}

// anthroSSE converts an OpenAI chunk stream into Anthropic events. Tool call
// block starts are deferred until both id and name are known so the emitted
// tool_use block is always complete — a missing id/name would break the client's
// tool flow when it echoes the id back in tool_result.
type anthroSSE struct {
	w        io.Writer
	model    string
	id       string
	nextIdx  int
	textOpen bool
	textIdx  int
	tools    map[int]*anthroTool
	finished bool
	outTok   int
	// promptTok, cachedTok and usageSeen record the upstream's own usage chunk,
	// which OpenAI-compatible gateways only send when stream_options asks for it.
	promptTok int
	cachedTok int
	usageSeen bool
	// streamErr holds an error the upstream reported as a stream event rather
	// than as an HTTP status, so the caller can account for it as a failure.
	streamErr string
}

// usage reports this stream's token counts. Without an upstream usage chunk the
// output count is the translator's text-length estimate and the input count is
// unknown, so the result is marked unreported rather than passed off as exact.
//
// Input is normalised the same way the non-streaming path normalises it:
// OpenAI's prompt_tokens already counts the cached tokens, so the cached count
// is subtracted out. Leaving it in double-counts every cached token — once as
// fresh input and once as a cache read — which halves the reported cache hit
// rate of a well-cached conversation and inflates its input token total.
func (c *anthroSSE) usage() tokenUsage {
	return tokenUsage{
		Input:     freshPrompt(c.promptTok, c.cachedTok),
		Output:    c.outTok,
		CacheRead: c.cachedTok,
		Reported:  c.usageSeen,
	}
}

type anthroTool struct {
	idx     int
	id      string
	name    string
	started bool
	args    strings.Builder
}

// translateOpenAIStream consumes an OpenAI streaming SSE response and writes the
// equivalent Anthropic event stream (message_start / content_block_* /
// message_delta / message_stop) so Claude Code can consume it unchanged.
// A non-nil error means the upstream stream was cut abnormally (read
// error / idle timeout); an Anthropic `error` event has already been emitted.
// The returned usage is what the upstream reported, or a length-based estimate
// when it reported nothing.
func translateOpenAIStream(stream io.Reader, w io.Writer, model string) (tokenUsage, error) {
	c := &anthroSSE{w: w, model: model, tools: map[int]*anthroTool{}}
	c.start()

	sc := bufio.NewScanner(stream)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		d := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if d == "" {
			continue
		}
		if d == "[DONE]" {
			break
		}
		c.handleChunk([]byte(d))
	}
	if sc.Err() != nil {
		// The upstream connection died or went silent mid-stream. Emit a terminal
		// error event so the client fails fast instead of waiting forever for the
		// missing message_stop.
		if !c.finished {
			c.emit("error", map[string]interface{}{
				"type":  "error",
				"error": map[string]interface{}{"type": "api_error", "message": truncate(sc.Err().Error(), 300)},
			})
		}
		return c.usage(), sc.Err()
	}
	if !c.finished {
		c.finish("")
	}
	if c.streamErr != "" {
		return c.usage(), fmt.Errorf("%w: %s", errUpstreamStream, c.streamErr)
	}
	return c.usage(), nil
}

func (c *anthroSSE) start() {
	c.id = "msg_" + randHex(8)
	c.emit("message_start", map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id":            c.id,
			"type":          "message",
			"role":          "assistant",
			"model":         c.model,
			"content":       []interface{}{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         map[string]interface{}{"input_tokens": 0, "output_tokens": 1},
		},
	})
}

func (c *anthroSSE) emit(event string, data interface{}) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	fmt.Fprintf(c.w, "event: %s\ndata: %s\n\n", event, b)
}

func (c *anthroSSE) handleChunk(d []byte) {
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			// Cached tokens sit inside prompt_tokens; the page reads them as the
			// cache hit count.
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(d, &chunk) != nil {
		return
	}
	if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
		c.promptTok = chunk.Usage.PromptTokens
		c.cachedTok = chunk.Usage.PromptTokensDetails.CachedTokens
		c.usageSeen = true
		// Prefer the upstream's own completion count over the running estimate.
		if chunk.Usage.CompletionTokens > 0 {
			c.outTok = chunk.Usage.CompletionTokens
		}
	}
	if chunk.Error != nil {
		msg := chunk.Error.Message
		if msg == "" {
			msg = "upstream error"
		}
		c.emit("error", map[string]interface{}{
			"type":  "error",
			"error": map[string]interface{}{"type": "api_error", "message": msg},
		})
		c.finished = true
		// Remember it so the caller accounts for this request as a failure; the
		// error event has already been sent, so it is not emitted twice.
		c.streamErr = msg
		return
	}
	if len(chunk.Choices) == 0 {
		return
	}
	choice := chunk.Choices[0]

	if choice.Delta.Content != "" {
		if !c.textOpen {
			c.textIdx = c.nextIdx
			c.nextIdx++
			c.textOpen = true
			c.emit("content_block_start", map[string]interface{}{
				"type":  "content_block_start",
				"index": c.textIdx,
				"content_block": map[string]interface{}{
					"type": "text",
					"text": "",
				},
			})
		}
		c.emit("content_block_delta", map[string]interface{}{
			"type":  "content_block_delta",
			"index": c.textIdx,
			"delta": map[string]interface{}{
				"type": "text_delta",
				"text": choice.Delta.Content,
			},
		})
		c.outTok += estimateTokens(choice.Delta.Content)
	}

	for _, tc := range choice.Delta.ToolCalls {
		acc := c.tools[tc.Index]
		if acc == nil {
			acc = &anthroTool{idx: c.nextIdx}
			c.tools[tc.Index] = acc
			c.nextIdx++
		}
		if tc.ID != "" {
			acc.id = tc.ID
		}
		if tc.Function.Name != "" {
			acc.name = tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			c.outTok += estimateTokens(tc.Function.Arguments)
			if acc.started {
				c.emit("content_block_delta", map[string]interface{}{
					"type":  "content_block_delta",
					"index": acc.idx,
					"delta": map[string]interface{}{
						"type":         "input_json_delta",
						"partial_json": tc.Function.Arguments,
					},
				})
			} else {
				acc.args.WriteString(tc.Function.Arguments)
			}
		}
		if !acc.started && acc.id != "" && acc.name != "" {
			c.openToolBlock(acc)
		}
	}

	if choice.FinishReason != nil {
		c.finish(*choice.FinishReason)
	}
}

func (c *anthroSSE) openToolBlock(acc *anthroTool) {
	if c.textOpen {
		c.emit("content_block_stop", map[string]interface{}{
			"type":  "content_block_stop",
			"index": c.textIdx,
		})
		c.textOpen = false
	}
	c.emit("content_block_start", map[string]interface{}{
		"type":  "content_block_start",
		"index": acc.idx,
		"content_block": map[string]interface{}{
			"type":  "tool_use",
			"id":    acc.id,
			"name":  acc.name,
			"input": map[string]interface{}{},
		},
	})
	acc.started = true
	if acc.args.Len() > 0 {
		c.emit("content_block_delta", map[string]interface{}{
			"type":  "content_block_delta",
			"index": acc.idx,
			"delta": map[string]interface{}{
				"type":         "input_json_delta",
				"partial_json": acc.args.String(),
			},
		})
	}
}

func (c *anthroSSE) finish(reason string) {
	if c.finished {
		return
	}
	c.finished = true
	if c.textOpen {
		c.emit("content_block_stop", map[string]interface{}{
			"type":  "content_block_stop",
			"index": c.textIdx,
		})
		c.textOpen = false
	}
	// Close the open tool blocks in INDEX order, not map order. Anthropic's
	// streaming contract numbers every content block with `index`, and a client
	// that builds the message from those indexes expects the blocks to close in
	// that same order. Ranging over the map made the order depend on Go's
	// randomised iteration, so the same reply could close block 2 before block 1.
	order := make([]int, 0, len(c.tools))
	for i := range c.tools {
		order = append(order, i)
	}
	sort.Ints(order)
	for _, i := range order {
		if acc := c.tools[i]; acc.started {
			c.emit("content_block_stop", map[string]interface{}{
				"type":  "content_block_stop",
				"index": acc.idx,
			})
		}
	}
	// Carry the upstream's real counts on the closing delta. message_start is
	// emitted before the stream is read, so it cannot know them; a client that
	// only reads message_start (as the DeepSeek Messages adapter does) would
	// otherwise take the placeholder zero as the prompt size. Input is normalised
	// the same way usage() and the non-streaming path normalise it, so the
	// cached tokens are not counted twice.
	c.emit("message_delta", map[string]interface{}{
		"type": "message_delta",
		"delta": map[string]interface{}{
			"stop_reason":   mapStreamStopReason(reason),
			"stop_sequence": nil,
		},
		"usage": map[string]interface{}{
			"input_tokens":                c.usage().Input,
			"output_tokens":               c.outTok,
			"cache_read_input_tokens":     c.cachedTok,
			"cache_creation_input_tokens": 0,
		},
	})
	c.emit("message_stop", map[string]interface{}{"type": "message_stop"})
}

// estimateTokens is a cheap output-token estimate (4 chars ≈ 1 token), used
// only for the usage field Claude Code displays.
func estimateTokens(s string) int {
	return max(1, len(s)/4)
}

// randHex returns n random hex bytes via crypto/rand, falling back to a time
// based value if the system entropy source is unavailable.
func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err == nil {
		return hex.EncodeToString(b)
	}
	return hex.EncodeToString([]byte(fmt.Sprint(time.Now().UnixNano())))[:2*n]
}

// estimateMissingInput fills in the input token count when the upstream did not
// report usage at all. Streaming gateways that ignore stream_options leave it
// unknown, and reporting a hard zero would systematically understate both the
// totals and TPM. The result stays marked unreported, so the model is shown as
// estimated rather than passing the number off as exact.
func estimateMissingInput(u tokenUsage, requestBody []byte) tokenUsage {
	if u.Reported || u.Input > 0 {
		return u
	}
	u.Input = estimateTokens(string(requestBody))
	return u
}

// handleOpenAIRequest serves a request whose route targets the OpenAI gateway:
// it translates the Anthropic body to OpenAI format, forwards it, and translates
// the reply back into Anthropic framing (JSON or SSE events). tracker accounts
// the call against the model it actually reaches.
func handleOpenAIRequest(w http.ResponseWriter, r *http.Request, req map[string]interface{}, openAIModel string, tracker *reqStat, rc reqConfig) {
	out := anthropicToOpenAIRequest(req, openAIModel)
	body, err := json.Marshal(out)
	if err != nil {
		http.Error(w, "translate request failed", 500)
		tracker.failure(catTranslateError, 0, "翻译请求失败: "+err.Error())
		return
	}
	stream, _ := req["stream"].(bool)
	model, _ := req["model"].(string)
	log.Printf("[%s] %s -> %s (openai) len=%d stream=%v\n", time.Now().Format("15:04:05"), model, openAIModel, len(body), stream)

	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + rc.apiKey(),
		"Accept":        "application/json",
	}
	if stream {
		headers["Accept"] = "text/event-stream"
	}
	resp, err := postUpstream(r.Context(), rc.openAICompletionsURL(), body, headers, rc)
	if err != nil {
		log.Printf("[RESP] openai error: %v\n", err)
		tracker.failure(classifyError(err), 0, err.Error())
		respondUpstreamError(w, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(resp.Body)
		log.Printf("[RESP] openai status=%d body=%s\n", resp.StatusCode, truncate(string(respBody), 200))
		cat := classifyStatus(resp.StatusCode)
		if cat == "" {
			cat = catUpstream4xx
		}
		tracker.failure(cat, resp.StatusCode, "上游返回 HTTP "+strconv.Itoa(resp.StatusCode))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(translateOpenAIError(resp.StatusCode, respBody))
		return
	}

	isUpstreamSSE := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	if stream && isUpstreamSSE {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		flusher, _ := w.(http.Flusher)
		fw := &flushWriter{w: w, f: flusher}
		// The upstream body is bounded by bodyIdle: a stream that stops emitting
		// (stalled model, dead connection) is cut with an Anthropic error event
		// instead of leaving the client hanging.
		usage, err := translateOpenAIStream(newIdleReader(resp.Body, rc.bodyIdle()), fw, openAIModel)
		if err != nil {
			log.Printf("[STREAM_END] openai stream error: %v\n", err)
			tracker.failure(classifyError(err), resp.StatusCode, err.Error())
			return
		}
		log.Printf("[STREAM_END] openai stream ok\n")
		tracker.success(estimateMissingInput(usage, body))
		return
	}

	respBody, err := io.ReadAll(newIdleReader(resp.Body, rc.bodyIdle()))
	if err != nil {
		log.Printf("[RESP] openai read error: %v\n", err)
		tracker.failure(classifyError(err), resp.StatusCode, err.Error())
		respondUpstreamError(w, err)
		return
	}
	if len(bytes.TrimSpace(respBody)) == 0 {
		log.Printf("[RESP] openai empty body\n")
		tracker.failure(catEmptyResponse, 200, "上游返回空响应")
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"empty_response\",\"message\":\"upstream returned empty\"}}\n\n")
		return
	}

	translated, terr := openAIResponseToAnthropic(respBody)
	if terr != nil {
		log.Printf("[RESP] openai translate error: %v\n", terr)
		tracker.failure(catTranslateError, 0, "翻译上游回复失败: "+terr.Error())
		respondUpstreamError(w, terr)
		return
	}
	log.Printf("[RESP] openai status=%d\n", resp.StatusCode)
	usage := extractOpenAIUsage(respBody, false)

	if !stream {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.Write(translated)
		tracker.success(usage)
		return
	}

	// The client asked for a stream but the upstream answered with a plain
	// completion (gateway ignored "stream"): wrap the translated message into
	// the SSE events Claude Code expects.
	sse, sseErr := anthropicMessageToSSE(translated, openAIModel)
	if sseErr != nil {
		log.Printf("[RESP] openai sse translate error: %v\n", sseErr)
		tracker.failure(catTranslateError, 0, "翻译上游回复为 SSE 失败: "+sseErr.Error())
		respondUpstreamError(w, sseErr)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	fw := &flushWriter{w: w, f: flusher}
	_, _ = fw.Write(sse)
	log.Printf("[STREAM_END] openai non-stream wrapped as sse\n")
	tracker.success(usage)
}

// anthropicMessageToSSE converts a translated Anthropic message JSON into the
// SSE event sequence Claude Code expects (message_start → content blocks →
// message_delta → message_stop).
func anthropicMessageToSSE(translated []byte, model string) ([]byte, error) {
	var msg struct {
		ID         string                 `json:"id"`
		Content    []interface{}          `json:"content"`
		StopReason string                 `json:"stop_reason"`
		StopSeq    interface{}            `json:"stop_sequence"`
		Usage      map[string]interface{} `json:"usage"`
	}
	if err := json.Unmarshal(translated, &msg); err != nil {
		return nil, err
	}
	write := func(buf *bytes.Buffer, event string, data interface{}) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(buf, "event: %s\ndata: %s\n\n", event, b)
	}
	var buf bytes.Buffer
	id := msg.ID
	if id == "" {
		id = "msg_" + randHex(8)
	}
	write(&buf, "message_start", map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id": id, "type": "message", "role": "assistant", "model": model,
			"content": []interface{}{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": msg.Usage,
		},
	})
	for i, blk := range msg.Content {
		b, ok := blk.(map[string]interface{})
		if !ok {
			continue
		}
		blockType, _ := b["type"].(string)
		write(&buf, "content_block_start", map[string]interface{}{
			"type": "content_block_start", "index": i, "content_block": b,
		})
		switch blockType {
		case "text":
			if text, ok := b["text"].(string); ok {
				write(&buf, "content_block_delta", map[string]interface{}{
					"type": "content_block_delta", "index": i,
					"delta": map[string]interface{}{"type": "text_delta", "text": text},
				})
			}
		case "tool_use":
			if input, ok := b["input"]; ok {
				// Exact, never truncated: a cut-off partial_json is not
				// parseable, so the client drops the tool call.
				write(&buf, "content_block_delta", map[string]interface{}{
					"type": "content_block_delta", "index": i,
					"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": jsonStringExact(input)},
				})
			}
		}
		write(&buf, "content_block_stop", map[string]interface{}{
			"type": "content_block_stop", "index": i,
		})
	}
	write(&buf, "message_delta", map[string]interface{}{
		"type":  "message_delta",
		"delta": map[string]interface{}{"stop_reason": msg.StopReason, "stop_sequence": nil},
		"usage": msg.Usage,
	})
	write(&buf, "message_stop", map[string]interface{}{"type": "message_stop"})
	return buf.Bytes(), nil
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	startedAt := stats.now()

	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		http.Error(w, "read body failed", 500)
		return
	}

	// This endpoint is a passthrough, so the model name comes straight from the
	// client body; the collector caps how many distinct names it will track.
	var req map[string]interface{}
	json.Unmarshal(body, &req)
	model, _ := req["model"].(string)
	tracker := stats.beginReqAt(startedAt, model, model, protocolOpenAI)

	// The scheme's [chat] upstream serves this passthrough; resolveChat has already
	// established that it speaks the OpenAI protocol. A scheme on the anthropic
	// protocol with no [chat] table has no passthrough upstream, which is reported
	// rather than answered by silently borrowing another gateway.
	rc := snapshotConfig()
	if s := rc.scheme; s != nil && s.Chat.Name != "" {
		rc = rc.forUpstream(s.Chat)
	} else {
		log.Printf("[RESP] chat: the active scheme declares no openai [chat] upstream\n")
		tracker.failure(catUpstream4xx, 0, "当前方案没有 openai 协议的 [chat] 上游")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(502)
		w.Write([]byte(`{"error":{"message":"no openai chat upstream configured in the active scheme","type":"api_error"}}`))
		return
	}
	resp, err := postUpstream(r.Context(), rc.openAICompletionsURL(), body, map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + rc.apiKey(),
	}, rc)
	if err != nil {
		log.Printf("[RESP] chat error: %v\n", err)
		tracker.failure(classifyError(err), 0, err.Error())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(502)
		w.Write([]byte(`{"error":{"message":"upstream error","type":"api_error"}}`))
		return
	}
	defer resp.Body.Close()

	if cat := classifyStatus(resp.StatusCode); cat != "" {
		tracker.failure(cat, resp.StatusCode, "上游返回 HTTP "+strconv.Itoa(resp.StatusCode))
	}

	// Framing headers are dropped for the same reason as on /v1/messages: this
	// body is forwarded through an idle-bounded reader, never as the upstream
	// framed it.
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	isSSE := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	captured := newBodyCapture(isSSE)
	// A streaming gateway can report a failure as an event inside an HTTP 200
	// response. Watching each line as it passes catches that without buffering
	// the stream.
	watcher := newSSEErrorWatcher(io.MultiWriter(w, captured))
	if _, err := io.Copy(watcher, newIdleReader(resp.Body, rc.bodyIdle())); err != nil {
		// Headers already committed; cut the connection so the client unblocks.
		log.Printf("[RESP] chat body error: %v\n", err)
		tracker.failure(classifyError(err), resp.StatusCode, err.Error())
		return
	}
	if msg, isErr := watcher.Error(); isErr {
		log.Printf("[RESP] chat upstream stream error: %s\n", truncate(msg, 200))
		tracker.failure(catUpstreamStreamError, resp.StatusCode, msg)
		return
	}
	if !captured.Complete() {
		tracker.success(tokenUsage{Input: estimateTokens(string(body))})
		return
	}
	tracker.success(extractOpenAIUsage(captured.Bytes(), isSSE))
}
