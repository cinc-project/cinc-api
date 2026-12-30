package cinc

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cinc-project/cinc-api/internal/signing"
)

// retryBaseDelay is the wait before the first retry; each subsequent attempt
// doubles it. With the default maxRetries of 2 a failing GET adds at most
// 300ms, which is enough to let a server finish a restart or a load balancer
// pick a different backend — the point of retrying at all.
const retryBaseDelay = 100 * time.Millisecond

// maxRetryAfter caps the wait a 503's Retry-After header can ask for, so a
// server (or a proxy in front of it) cannot stall a caller for minutes.
const maxRetryAfter = 10 * time.Second

// maxBackoff caps the exponential wait between retries, so a large
// WithMaxRetries cannot stall a caller for minutes between attempts.
const maxBackoff = 10 * time.Second

// pooled caches pooledTransport's result and the transport it was copied from.
var pooled struct {
	sync.Mutex
	base, copy *http.Transport
}

// pooledTransport returns the default client's transport: a copy of
// http.DefaultTransport that keeps an idle connection for each parallel
// cookbook transfer. Go keeps two per host, so over HTTP/1.1 (all S3 speaks)
// most transfers would close their connection and the next would pay for a new
// TLS handshake.
//
// The copy is shared by every client, as http.DefaultTransport is, so a
// program that builds many clients does not leave each one's connections idle.
// It returns nil, meaning http.DefaultTransport itself, when the program has
// put its own RoundTripper there, set its MaxIdleConnsPerHost, or customized
// how it connects: a copy made before such a change would bypass the program's
// proxy or TLS policy.
func pooledTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || base.MaxIdleConnsPerHost != 0 || customConnections(base) {
		return nil
	}
	pooled.Lock()
	defer pooled.Unlock()
	if pooled.base != base {
		pooled.base, pooled.copy = base, base.Clone()
		pooled.copy.MaxIdleConnsPerHost = maxParallelTransfers
	}
	return pooled.copy
}

// defaultDial identifies the DialContext http.DefaultTransport starts with.
var defaultDial = func() uintptr {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		return funcID(tr.DialContext)
	}
	return 0
}()

// customConnections reports whether tr's proxy, dialers or TLS settings differ
// from those http.DefaultTransport starts with.
func customConnections(tr *http.Transport) bool {
	if funcID(tr.Proxy) != funcID(http.ProxyFromEnvironment) || funcID(tr.DialContext) != defaultDial ||
		tr.DialTLSContext != nil || tr.Dial != nil || tr.DialTLS != nil { //nolint:staticcheck // deprecated, but still honored by net/http
		return true
	}
	// net/http itself fills in NextProtos when it sets up HTTP/2.
	cfg := tr.TLSClientConfig
	return cfg != nil && !reflect.DeepEqual(cfg, &tls.Config{NextProtos: cfg.NextProtos})
}

// funcID returns the code pointer of the func f, 0 if it is nil. It tells a
// func from a different one, not two closures of one func apart.
func funcID(f any) uintptr { return reflect.ValueOf(f).Pointer() }

// doRaw sends a signed request and returns the raw response body.
// The caller owns closing nothing — the body is fully read and closed here.
//
// Every attempt goes through doOnce, so a retry resends the same body and is
// signed afresh with a new timestamp.
func (c *Client) doRaw(ctx context.Context, method, path string, body []byte) ([]byte, *Response, error) {
	if err := checkPathSegments(path); err != nil {
		return nil, nil, err
	}
	for attempt := 0; ; attempt++ {
		data, resp, err := c.doOnce(ctx, method, path, body)
		status := 0
		var hdr http.Header
		if resp != nil {
			status = resp.StatusCode
			hdr = resp.HTTPResponse.Header
		}
		if !retryable(method, status, err) {
			return data, resp, err
		}
		if !c.backoff(ctx, attempt, c.retryAfter(status, hdr)) {
			return data, resp, giveUp(ctx, err)
		}
	}
}

// giveUp is the error a retry loop returns when it stops retrying err: err
// itself once the retries are spent, or, when the caller's context ended
// during the wait, an error that matches ctx.Err() and still wraps err, so
// errors.Is(err, context.Canceled) holds and the server's answer is kept.
func giveUp(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("cinc: gave up retrying: %w (last attempt: %w)", ctxErr, err)
	}
	return err
}

// checkPathSegments refuses a request path (before any query) with an empty,
// "." or ".." segment. Every one comes from an empty or dot name, and none is
// harmless: the server's router drops an empty trailing segment, so DELETE
// /data/<bag>/ (an empty item id) would delete the whole bag, and a dot
// segment names a different object to any proxy that normalizes the path.
// esc passes all three through unchanged, so this check is what stops them.
//
// It also refuses a "#" anywhere: it starts a fragment, which is never sent, so
// DELETE /data/<bag>/#1 would go out as DELETE /data/<bag>/. Only a path given
// to Do can hold one, since esc and url.Values escape it.
func checkPathSegments(path string) error {
	if strings.Contains(path, "#") {
		return fmt.Errorf("cinc: request path %q has an unescaped \"#\", which would cut it short; escape it as %%23", path)
	}
	p, _, _ := strings.Cut(path, "?")
	for seg := range strings.SplitSeq(strings.TrimPrefix(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("cinc: request path %q has an empty, \".\" or \"..\" path segment; is a name empty?", path)
		}
	}
	return nil
}

// retryable reports whether a signed request that ended with status and err
// may be sent again. A GET may repeat any transient failure (shouldRetry).
// Any other method may repeat only a 503: the server refused the request
// without processing it (erchef answers 503 when its key-generation pool is
// empty), whereas a 500, 502 or 504 may follow a create or delete that was
// applied, and a wire failure may have happened after the server acted.
func retryable(method string, status int, err error) bool {
	if method == http.MethodGet {
		return shouldRetry(status, err)
	}
	return status == http.StatusServiceUnavailable
}

// shouldRetry reports whether a failed attempt is transient: a 5xx response,
// or a failure on the wire. status is 0 when no HTTP response arrived. A
// non-2xx response surfaces as an error too, which is why the status is
// checked rather than the error alone — otherwise every 4xx (not-found,
// forbidden, ...) would look like a failure worth repeating. 501 and 505 say
// the server cannot handle the request at all, so they are not transient.
func shouldRetry(status int, err error) bool {
	switch status {
	case http.StatusNotImplemented, http.StatusHTTPVersionNotSupported:
		return false
	}
	return status >= 500 || isRetriable(err)
}

// backoff waits before retry number attempt (0-based), or for atLeast if that
// is longer (see retryAfter). The wait doubles with each attempt up to
// maxBackoff and is jittered over its upper half, so clients failing together
// (parallel creates draining erchef's key pool) do not retry in lockstep. It
// reports false, without waiting, once maxRetries is spent or the caller's
// context has ended, or if ctx ends during the wait: either way the caller
// should give up.
func (c *Client) backoff(ctx context.Context, attempt int, atLeast time.Duration) bool {
	if attempt >= c.opts.maxRetries || ctx.Err() != nil {
		return false
	}
	d := maxBackoff
	if attempt < 20 { // 100ms<<20 is far past the cap; a larger shift could overflow
		d = min(retryBaseDelay<<attempt, maxBackoff)
	}
	d = d/2 + rand.N(d/2)
	return c.sleep(ctx, max(d, atLeast))
}

// retryAfter returns the wait a 503 response's Retry-After header asks for,
// either delay-seconds or an HTTP date, capped at maxRetryAfter. It returns
// 0 for any other status and for a missing, unparseable or past value.
func (c *Client) retryAfter(status int, h http.Header) time.Duration {
	if status != http.StatusServiceUnavailable {
		return 0
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	var d time.Duration
	if secs, err := strconv.Atoi(v); err == nil {
		// Bound the seconds before scaling to nanoseconds can overflow.
		return time.Duration(min(max(secs, 0), int(maxRetryAfter/time.Second))) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && strings.Trim(v, "0123456789") == "" {
		// A valid delay can exceed the range of int on either word size.
		return maxRetryAfter
	} else if at, err := http.ParseTime(v); err == nil {
		d = at.Sub(c.clock())
	}
	return min(max(d, 0), maxRetryAfter)
}

// doTransfer sends an unsigned request to a pre-signed bookshelf URL, the
// file-transfer half of cookbook upload and download. It must never carry
// Chef signing headers, so it bypasses doOnce and goes through
// transferClient, whose timeout is WithTransferTimeout rather than the API
// client's.
//
// Transient failures are retried with the same policy as signed GETs:
// shouldRetry, backoff and WithMaxRetries. A timeout is the exception: a file
// too big for WithTransferTimeout would only time out again. newReq is called once per attempt
// so each one sends its body from the start. handle consumes a 2xx response;
// an error it returns is retried only if it wraps a transportErr, so a
// failure reading the body is retried while a local disk error is not.
func (c *Client) doTransfer(ctx context.Context, newReq func() (*http.Request, error), handle func(*http.Response) error) error {
	for attempt := 0; ; attempt++ {
		status, hdr, err := c.transferOnce(newReq, handle)
		if errors.Is(err, context.DeadlineExceeded) || !shouldRetry(status, err) {
			return err
		}
		if !c.backoff(ctx, attempt, c.retryAfter(status, hdr)) {
			return giveUp(ctx, err)
		}
	}
}

// transferOnce makes one doTransfer attempt, returning the response status
// (0 if none arrived) and headers (nil if none arrived) alongside any error.
func (c *Client) transferOnce(newReq func() (*http.Request, error), handle func(*http.Response) error) (int, http.Header, error) {
	req, err := newReq()
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.transferClient.Do(req)
	if err != nil {
		// The *url.Error repeats the URL, whose query holds a pre-signed
		// URL's credentials; keep them out of the message.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			ue.URL = redactQuery(req.URL)
		}
		return 0, nil, &transportErr{fmt.Errorf("cinc: bookshelf %s: %w", req.Method, err)}
	}
	defer func() {
		// Drain what a handler left unread (it may stop early on a
		// checksum mismatch), so the connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		er := newErrorResponse(req.Method, redactQuery(req.URL), resp.StatusCode, nil)
		er.Messages = transferErrorMessages(body)
		return resp.StatusCode, resp.Header, er
	}
	return resp.StatusCode, resp.Header, handle(resp)
}

// s3ErrorRE picks the Code and Message out of an S3 (or bookshelf) XML error.
var s3ErrorRE = regexp.MustCompile(`(?s)<Code>(.*?)</Code>.*?<Message>(.*?)</Message>`)

// transferErrorMessages is what an error from a pre-signed URL reports of its
// body. An S3 error can echo the request's credentials (SignatureDoesNotMatch
// includes the canonical request, the access key and the signature), so only
// its Code and Message are kept; any other body is capped like an API one.
// Both are sanitized, as newErrorResponse sanitizes an API error.
func transferErrorMessages(body []byte) []string {
	if m := s3ErrorRE.FindSubmatch(body); m != nil {
		return []string{sanitizeServerText(string(m[1]) + ": " + string(m[2]))}
	}
	if s := rawErrorText(body); s != "" {
		return []string{s}
	}
	return nil
}

// redactQuery returns u without its query string, which for a pre-signed
// bookshelf or S3 URL carries the signature and credentials.
func redactQuery(u *url.URL) string {
	r := *u
	r.RawQuery, r.ForceQuery = "", false
	return r.String()
}

// wireReader marks read errors from a response body as transport failures,
// so doTransfer can tell a connection that died mid-body from a failure on
// the consuming side.
type wireReader struct{ r io.Reader }

func (w wireReader) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if err != nil && err != io.EOF {
		err = &transportErr{err}
	}
	return n, err
}

// transportErr marks a failure that happened on the wire, as opposed to a
// client-side one — an unbuildable request, a signing failure — which would
// fail identically however many times it is repeated.
type transportErr struct{ err error }

func (e *transportErr) Error() string { return e.err.Error() }
func (e *transportErr) Unwrap() error { return e.err }

// isRetriable reports whether err is a wire failure a GET may safely repeat.
// Cancellation never retries: the caller is done waiting. Neither does a
// failed TLS handshake that will fail the same way next time. An http.Client
// timeout does, as chef-client retries one; it matches
// context.DeadlineExceeded just as the caller's own deadline does, so that is
// told apart by backoff, which never retries once the caller's context has
// ended.
func isRetriable(err error) bool {
	if _, ok := errors.AsType[*transportErr](err); !ok {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	return !isPermanentTLSError(err)
}

// isPermanentTLSError reports whether err is a TLS failure that repeating the
// request cannot fix: a certificate that failed verification (unknown
// authority, wrong hostname, expired or otherwise invalid, or no roots to
// verify against), or a server that is not speaking TLS on an https:// URL.
// Chef's own client makes the same call for "certificate verify failed".
func isPermanentTLSError(err error) bool {
	// net/http replaces the tls.RecordHeaderError of a plain-HTTP reply with
	// an unwrapped errors.New, so the message is all there is to match.
	if strings.Contains(err.Error(), "server gave HTTP response to HTTPS client") {
		return true
	}
	var (
		verifyErr  *tls.CertificateVerificationError
		authErr    x509.UnknownAuthorityError
		hostErr    x509.HostnameError
		invalidErr x509.CertificateInvalidError
		rootsErr   x509.SystemRootsError
		headerErr  tls.RecordHeaderError
	)
	return errors.As(err, &verifyErr) || errors.As(err, &authErr) ||
		errors.As(err, &hostErr) || errors.As(err, &invalidErr) ||
		errors.As(err, &rootsErr) || errors.As(err, &headerErr)
}

// apiVersionKey is the context key withServerAPIVersion stores under.
type apiVersionKey struct{}

// withServerAPIVersion makes requests sent with ctx ask for (and sign) server
// API version v instead of signing.ServerAPIVersion. It exists for the few
// requests whose body only a newer API version accepts — see uploadCookbook.
func withServerAPIVersion(ctx context.Context, v string) context.Context {
	return context.WithValue(ctx, apiVersionKey{}, v)
}

// requestedAPIVersion returns the server API version ctx asks for, or "" for
// the default. erchef parses the header as an integer and re-formats it to
// rebuild the string it verifies, so the version is canonicalized the same
// way ("02" is signed as "2"), and anything else is refused here rather than
// coming back as a 401 that blames the key.
func requestedAPIVersion(ctx context.Context) (string, error) {
	v, _ := ctx.Value(apiVersionKey{}).(string)
	if v == "" {
		return "", nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return "", fmt.Errorf("cinc: invalid server API version %q: want a non-negative integer", v)
	}
	return strconv.Itoa(n), nil
}

func (c *Client) doOnce(ctx context.Context, method, path string, body []byte) ([]byte, *Response, error) {
	u := c.baseURLStr + path
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, nil, fmt.Errorf("cinc: build request: %w", err)
	}
	apiVersion, err := requestedAPIVersion(ctx)
	if err != nil {
		return nil, nil, err
	}
	// Sign exactly the path net/http puts on the wire, which is what erchef
	// verifies: the escaped path, without the query string (the v1.3 protocol
	// leaves it out).
	hdrs, err := signing.SignHeaders(signing.Request{
		Method: method, Path: req.URL.EscapedPath(), Body: body,
		UserID: c.clientName, Timestamp: c.timestamp(),
		APIVersion: apiVersion,
	}, c.key)
	if err != nil {
		return nil, nil, err
	}
	maps.Copy(req.Header, hdrs)
	req.Header.Set("X-Chef-Version", c.opts.chefVersion)
	req.Header.Set("User-Agent", c.opts.userAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	httpResp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, &transportErr{fmt.Errorf("cinc: %s %s: %w", method, path, err)}
	}
	defer httpResp.Body.Close()
	data, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, nil, &transportErr{fmt.Errorf("cinc: read body: %w", err)}
	}
	resp := &Response{HTTPResponse: httpResp, StatusCode: httpResp.StatusCode}
	if httpResp.StatusCode >= 300 && httpResp.StatusCode < 400 {
		return data, resp, redirectError(method, path, httpResp)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return data, resp, newErrorResponse(method, path, httpResp.StatusCode, data)
	}
	return data, resp, nil
}

// redirectError reports a 3xx to a signed request, which the client does not
// follow (see refuseRedirect). It names the Location, resolved against the
// request URL, so a misconfigured server URL or proxy is easy to spot. The
// Location is server text, so it is sanitized like an error body.
func redirectError(method, path string, r *http.Response) *ErrorResponse {
	where := "no Location"
	if loc, err := r.Location(); err == nil {
		where = loc.String()
	} else if raw := r.Header.Get("Location"); raw != "" {
		where = raw
	}
	return &ErrorResponse{
		Method: method, Path: path, StatusCode: r.StatusCode,
		Messages: []string{"the server redirected to " + sanitizeServerText(where) +
			", and signed requests do not follow redirects; check the server URL"},
	}
}

// do sends a signed request, decoding a 2xx JSON body into T.
func do[T any](ctx context.Context, c *Client, method, path string, body any) (T, *Response, error) {
	var zero T
	var encoded []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return zero, nil, fmt.Errorf("cinc: marshal body: %w", err)
		}
		encoded = b
	}
	data, resp, err := c.doRaw(ctx, method, path, encoded)
	if err != nil {
		return zero, resp, err
	}
	// Every Chef GET answers with a JSON document. An empty or null one
	// (from a misbehaving proxy or cache) would otherwise decode as an empty
	// object, which a read-modify-write would then write back.
	if method == http.MethodGet && (len(bytes.TrimSpace(data)) == 0 || string(bytes.TrimSpace(data)) == "null") {
		return zero, resp, fmt.Errorf("cinc: GET %s: empty response body", path)
	}
	var out T
	if len(data) > 0 {
		if err := json.Unmarshal(data, &out); err != nil {
			return zero, resp, fmt.Errorf("cinc: decode response: %w", err)
		}
	}
	return out, resp, nil
}
