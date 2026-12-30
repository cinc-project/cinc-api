// transport_test.go
package cinc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cinc-project/cinc-api/internal/signing"
)

// collectAuthSig reassembles the X-Ops-Authorization-N chunks from an HTTP
// request into a single base64 string.
func collectAuthSig(r *http.Request) string {
	var b strings.Builder
	for i := 1; ; i++ {
		chunk := r.Header.Get("X-Ops-Authorization-" + strconv.Itoa(i))
		if chunk == "" {
			break
		}
		b.WriteString(chunk)
	}
	return b.String()
}

// TestTransport_SigningExcludesQueryString verifies that when a request path
// contains a query string the signing canonical path is stripped of the "?"
// and everything after it — i.e. the v1.3 spec requirement.
func TestTransport_SigningExcludesQueryString(t *testing.T) {
	const pathOnly = "/organizations/o/search/node"
	const qs = "q=name%3Aweb01&rows=10&start=0"
	var (
		capturedSig       string
		capturedTimestamp string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedSig = collectAuthSig(r)
		capturedTimestamp = r.Header.Get("X-Ops-Timestamp")
		w.Write([]byte(`{"total":0,"start":0,"rows":[]}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)

	if _, _, err := do[SearchResult](context.Background(), c, "GET",
		pathOnly+"?"+qs, nil); err != nil {
		t.Fatalf("do: %v", err)
	}

	// Verify the signature against a canonical request built with the path
	// ONLY (no query string).  If the bug is present the signature was over
	// path+qs and this will fail.
	sigBytes, err := base64.StdEncoding.DecodeString(capturedSig)
	if err != nil {
		t.Fatalf("decode sig: %v", err)
	}
	canonical := signing.CanonicalRequest(signing.Request{
		Method:    "GET",
		Path:      pathOnly,
		Body:      nil,
		UserID:    "c",
		Timestamp: capturedTimestamp,
	})
	digest := sha256.Sum256([]byte(canonical))
	key := testRSAKey(t)
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		t.Errorf("signature does not verify against path-only canonical request: %v\n"+
			"(this means the query string was included in the signed path)", err)
	}
}

func newTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := NewClient(Config{
		ServerURL: srv.URL, Org: "o", ClientName: "c", Key: testRSAKey(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDo_DecodesJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Ops-Authorization-1") == "" {
			t.Error("request was not signed")
		}
		w.Write([]byte(`{"name":"web01"}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{ Name string }
	got, resp, err := do[obj](context.Background(), c, "GET", "/nodes/web01", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "web01" || resp.StatusCode != 200 {
		t.Fatalf("got %+v status %d", got, resp.StatusCode)
	}
}

func TestDo_MapsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		w.Write([]byte(`{"error":["no node"]}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{ Name string }
	_, _, err := do[obj](context.Background(), c, "GET", "/nodes/x", nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestDo_ContextCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := newTestClient(t, srv)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	type obj struct{}
	if _, _, err := do[obj](ctx, c, "GET", "/x", nil); err == nil {
		t.Fatal("expected context error")
	}
}

// TestRetry_503ThenSuccess asserts that a GET retried on 503 eventually
// succeeds and that the server is hit exactly 3 times (2 failures + 1 success).
func TestRetry_503ThenSuccess(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"name":"ok"}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{ Name string }
	got, _, err := do[obj](context.Background(), c, "GET", "/nodes/x", nil)
	if err != nil {
		t.Fatalf("expected success after retries, got: %v", err)
	}
	if got.Name != "ok" {
		t.Fatalf("unexpected body: %+v", got)
	}
	if n := hits.Load(); n != 3 {
		t.Fatalf("server hit %d times, want 3", n)
	}
}

// TestRetry_ContextCancelledNoRetry asserts that a cancelled context causes
// exactly one attempt (no retries) — validates the isNetErr fix for Issue 3.
func TestRetry_ContextCancelledNoRetry(t *testing.T) {
	var hits atomic.Int32
	// Use a channel to synchronise: the handler blocks until the client
	// has cancelled the context, ensuring the cancellation is observed.
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		close(ready) // signal we're in the handler
		// Block until the request context is cancelled (client gone).
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		type obj struct{}
		_, _, err := do[obj](ctx, c, "GET", "/nodes/x", nil)
		done <- err
	}()

	<-ready  // wait until the handler is entered
	cancel() // cancel only after the first request is in-flight

	err := <-done
	if err == nil {
		t.Fatal("expected error after context cancel")
	}
	// Give any spurious retry a moment to arrive, then check.
	if n := hits.Load(); n != 1 {
		t.Fatalf("server hit %d times after context cancel, want 1 (no retries)", n)
	}
}

// A non-GET that fails with a 5xx other than 503 is not retried: the server
// may have applied it, so repeating a create or delete is not safe.
func TestRetry_NonGetOther5xxNotRetried(t *testing.T) {
	for _, code := range []int{500, 502, 504} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(code)
			}))
			defer srv.Close()
			c := newTestClient(t, srv)
			recordSleeps(c)
			type obj struct{}
			_, _, err := do[obj](context.Background(), c, "POST", "/nodes", map[string]any{"name": "x"})
			if err == nil {
				t.Fatalf("expected error for %d", code)
			}
			if n := hits.Load(); n != 1 {
				t.Fatalf("POST hit %d times, want exactly 1 (a %d may have been applied)", n, code)
			}
		})
	}
}

// A 503 means the server refused the request without processing it (erchef
// answers one when its key-generation pool is empty), so every method is
// retried (#89). Each retry resends the same body, signed afresh with a new
// timestamp.
func TestRetry_503RetriedForEveryMethod(t *testing.T) {
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			key := testRSAKey(t)
			var (
				hits       atomic.Int32
				bodies     []string
				timestamps []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				verifySignature(t, r, key)
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(b))
				timestamps = append(timestamps, r.Header.Get("X-Ops-Timestamp"))
				if hits.Add(1) < 3 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Write([]byte(`{"name":"ok"}`))
			}))
			defer srv.Close()
			c := newTestClient(t, srv)
			recordSleeps(c)
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			c.clock = func() time.Time { now = now.Add(time.Second); return now }

			got, _, err := do[struct{ Name string }](context.Background(), c, method, "/users", map[string]any{"name": "x"})
			if err != nil {
				t.Fatalf("want success after 503 retries, got %v", err)
			}
			if got.Name != "ok" || hits.Load() != 3 {
				t.Fatalf("got %+v after %d attempts, want ok after 3", got, hits.Load())
			}
			for i, b := range bodies {
				if b != `{"name":"x"}` {
					t.Errorf("attempt %d body = %q, want the original body", i+1, b)
				}
			}
			if timestamps[0] == timestamps[1] || timestamps[1] == timestamps[2] {
				t.Errorf("timestamps = %v, want each attempt signed afresh", timestamps)
			}
		})
	}
}

// A 503 on a non-GET still stops after WithMaxRetries.
func TestRetry_503NonGetExhausted(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	recordSleeps(c)
	if _, _, err := do[map[string]any](context.Background(), c, "POST", "/users", map[string]any{"name": "x"}); err == nil {
		t.Fatal("want the 503 error")
	}
	if n := hits.Load(); n != 3 {
		t.Fatalf("POST hit %d times, want 3 (1 + maxRetries)", n)
	}
}

// A Retry-After header on a 503 sets the wait, capped at maxRetryAfter; it
// never shortens the normal backoff, and an unparseable one is ignored.
func TestRetry_503HonoursRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value string
		want  time.Duration // first wait
	}{
		{"seconds", "3", 3 * time.Second},
		{"http_date", now.Add(4 * time.Second).Format(http.TimeFormat), 4 * time.Second},
		{"capped", "3600", maxRetryAfter},
		{"duration_overflow", "9300000000", maxRetryAfter},
		{"integer_overflow", "99999999999999999999", maxRetryAfter},
		{"huge_negative", "-9300000000", retryBaseDelay},
		{"malformed_long_value", "99999999999999999999s", retryBaseDelay},
		{"shorter_than_backoff", "0", retryBaseDelay},
		{"past_date", now.Add(-time.Hour).Format(http.TimeFormat), retryBaseDelay},
		{"garbage", "soon", retryBaseDelay},
		{"negative", "-5", retryBaseDelay},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if hits.Add(1) == 1 {
					w.Header().Set("Retry-After", tc.value)
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			c := newTestClient(t, srv)
			c.clock = func() time.Time { return now }
			sleeps := recordSleeps(c)
			if _, _, err := do[map[string]any](context.Background(), c, "POST", "/users", map[string]any{}); err != nil {
				t.Fatal(err)
			}
			// Without a usable Retry-After the jittered backoff applies: the
			// upper half of the base delay.
			ok := len(*sleeps) == 1 && (*sleeps)[0] == tc.want
			if tc.want == retryBaseDelay {
				ok = len(*sleeps) == 1 && (*sleeps)[0] >= retryBaseDelay/2 && (*sleeps)[0] < retryBaseDelay
			}
			if !ok {
				t.Errorf("waits = %v, want [%v] (jittered over its upper half when it is the backoff)", *sleeps, tc.want)
			}
		})
	}
}

// TestRetry_Exhausted asserts that a persistently failing GET stops after
// 1 + maxRetries total attempts and surfaces the final error.
func TestRetry_Exhausted(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{}
	_, _, err := do[obj](context.Background(), c, "GET", "/x", nil)
	if err == nil {
		t.Fatal("expected error after retry exhaustion")
	}
	// defaultOptions sets maxRetries=2 -> 1 initial + 2 retries = 3 attempts.
	if n := hits.Load(); n != 3 {
		t.Fatalf("got %d hits, want 3 (1 + maxRetries)", n)
	}
}

// TestRetry_4xxNotRetried asserts that 4xx GET responses are NOT retried:
// they are not transient, so the server must be hit exactly once. This guards
// the isNetErr/serverErr split — without it every not-found/forbidden lookup
// silently incurs maxRetries extra round trips.
func TestRetry_4xxNotRetried(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 409} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(code)
				w.Write([]byte(`{"error":["nope"]}`))
			}))
			defer srv.Close()
			c := newTestClient(t, srv)
			type obj struct{}
			if _, _, err := do[obj](context.Background(), c, "GET", "/nodes/x", nil); err == nil {
				t.Fatalf("expected error for %d", code)
			}
			if n := hits.Load(); n != 1 {
				t.Fatalf("%d GET hit server %d times, want 1 (4xx must not be retried)", code, n)
			}
		})
	}
}

func TestTransport_SetsChefHeaders(t *testing.T) {
	var headers http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = r.Header.Clone()
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{}
	if _, _, err := do[obj](context.Background(), c, "GET", "/x", nil); err != nil {
		t.Fatal(err)
	}
	if got := headers.Get("X-Chef-Version"); got == "" {
		t.Error("missing X-Chef-Version header")
	}
	if got := headers.Get("User-Agent"); got == "" {
		t.Error("missing User-Agent header")
	}
	if got := headers.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}
}

func TestTransport_SetsContentTypeWithBody(t *testing.T) {
	var contentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{}
	if _, _, err := do[obj](context.Background(), c, "POST", "/x", map[string]int{"a": 1}); err != nil {
		t.Fatal(err)
	}
	if contentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json (POST with body)", contentType)
	}
}

func TestTransport_NoContentTypeForBodylessRequest(t *testing.T) {
	var contentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentType = r.Header.Get("Content-Type")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{}
	if _, _, err := do[obj](context.Background(), c, "GET", "/x", nil); err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		t.Errorf("Content-Type = %q on bodyless GET, want \"\"", contentType)
	}
}

func TestDo_MarshalError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("server should not be hit when marshalling fails")
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	// channels cannot be JSON-encoded.
	type obj struct{}
	_, _, err := do[obj](context.Background(), c, "POST", "/x", make(chan int))
	if err == nil {
		t.Fatal("expected marshal error")
	}
	if !strings.Contains(err.Error(), "marshal body") {
		t.Errorf("error %q should mention marshalling", err.Error())
	}
}

func TestDo_DecodeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{not valid json`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{ Name string }
	_, _, err := do[obj](context.Background(), c, "GET", "/x", nil)
	if err == nil {
		t.Fatal("expected decode error")
	}
	if !strings.Contains(err.Error(), "decode response") {
		t.Errorf("error %q should mention decoding", err.Error())
	}
}

func TestDo_EmptyBodyOK(t *testing.T) {
	// 204 No Content + empty body is a valid success — do should not error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	type obj struct{}
	_, resp, err := do[obj](context.Background(), c, "DELETE", "/x", nil)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if resp == nil || resp.StatusCode != 204 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestIsRetriable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		// A bare error is not a wire failure: doOnce marks the ones that are.
		{"unmarked", errors.New("connection refused"), false},
		{"client_side", fmt.Errorf("cinc: build request: %w", errors.New("bad URL")), false},
		{"wire", &transportErr{errors.New("connection refused")}, true},
		{"wire_wrapped", fmt.Errorf("outer: %w", &transportErr{errors.New("reset by peer")}), true},
		{"wire_but_canceled", &transportErr{fmt.Errorf("get: %w", context.Canceled)}, false},
		// A certificate that failed to verify fails again: retrying only
		// delays the error (#85).
		{"unknown_authority", &transportErr{fmt.Errorf("get: %w", x509.UnknownAuthorityError{})}, false},
		{"hostname", &transportErr{fmt.Errorf("get: %w", x509.HostnameError{Certificate: &x509.Certificate{}, Host: "h"})}, false},
		{"cert_invalid", &transportErr{fmt.Errorf("get: %w", x509.CertificateInvalidError{Reason: x509.Expired})}, false},
		{"cert_verification", &transportErr{fmt.Errorf("get: %w", &tls.CertificateVerificationError{Err: errors.New("x")})}, false},
		{"system_roots", &transportErr{fmt.Errorf("get: %w", x509.SystemRootsError{})}, false},
		// An HTTP server on an https:// URL answers every attempt the same way.
		{"record_header", &transportErr{fmt.Errorf("get: %w", tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"})}, false},
		{"http_on_https", &transportErr{errors.New("get: http: server gave HTTP response to HTTPS client")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetriable(tc.err); got != tc.want {
				t.Errorf("isRetriable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestTransport_BadURL_ReturnsError(t *testing.T) {
	c, _ := NewClient(Config{
		ServerURL: "https://h", Org: "o", ClientName: "c", Key: testRSAKey(t),
	})
	type obj struct{}
	// A path with a control character makes http.NewRequestWithContext fail.
	_, _, err := do[obj](context.Background(), c, "GET", "\n", nil)
	if err == nil {
		t.Fatal("expected request-build error")
	}
}

func TestDo_NetworkErrorRetried(t *testing.T) {
	// Use a server we immediately close: every request fails. With maxRetries=2
	// a GET should be attempted 3 times before giving up.
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	addr := srv.URL
	srv.Close()
	c, err := NewClient(Config{
		ServerURL: addr, Org: "o", ClientName: "c", Key: testRSAKey(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	type obj struct{}
	_, _, err = do[obj](context.Background(), c, "GET", "/x", nil)
	if err == nil {
		t.Fatal("expected error from dead server")
	}
}

// recordSleeps replaces the client's backoff with a recorder, so retry timing
// is asserted without the tests actually waiting.
func recordSleeps(c *Client) *[]time.Duration {
	var got []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) bool {
		got = append(got, d)
		return true
	}
	return &got
}

// A 5xx is retried, and the client waits longer before each attempt rather
// than firing every attempt inside the same microsecond.
func TestRetry_BacksOffBetweenAttempts(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(500)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	sleeps := recordSleeps(c)

	if _, _, err := do[map[string]any](context.Background(), c, "GET", "/nodes/x", nil); err == nil {
		t.Fatal("want an error from a persistent 500")
	}
	if got := attempts.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3 (initial + 2 retries)", got)
	}
	if len(*sleeps) != 2 {
		t.Fatalf("backoffs = %v, want 2", *sleeps)
	}
	if (*sleeps)[0] <= 0 || (*sleeps)[1] <= (*sleeps)[0] {
		t.Errorf("backoffs = %v, want increasing and positive", *sleeps)
	}
}

// A client-side failure - an unbuildable request, a signing error - will fail
// identically every time. Repeating it is pure waste.
func TestRetry_DoesNotRepeatClientSideErrors(t *testing.T) {
	c := newTestClient(t, httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) })))
	sleeps := recordSleeps(c)

	_, _, err := do[map[string]any](context.Background(), c, "GET", "/nodes/\x7f", nil)
	if err == nil {
		t.Fatal("want a build-request error")
	}
	if len(*sleeps) != 0 {
		t.Errorf("retried a client-side error %d times: %v", len(*sleeps), *sleeps)
	}
}

// A genuine network failure is still retried.
func TestRetry_StillRetriesNetworkErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) }))
	srv.Close() // nothing is listening: every attempt is a connection failure
	c := newTestClient(t, srv)
	sleeps := recordSleeps(c)

	if _, _, err := do[map[string]any](context.Background(), c, "GET", "/nodes/x", nil); err == nil {
		t.Fatal("want a connection error")
	}
	if len(*sleeps) != 2 {
		t.Errorf("backoffs = %v, want 2", *sleeps)
	}
}

// Cancelling during a backoff must abandon the retry immediately.
func TestRetry_BackoffHonoursContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)
	c.sleep = func(context.Context, time.Duration) bool { return false } // cancelled mid-wait

	start := time.Now()
	if _, _, err := do[map[string]any](context.Background(), c, "GET", "/nodes/x", nil); err == nil {
		t.Fatal("want the 503 error")
	}
	if time.Since(start) > time.Second {
		t.Error("did not abandon the retry promptly")
	}
}

// A GET whose TLS handshake fails verification is not retried: the same
// certificate fails the same way every time (#85). Each case is a real
// handshake so the test covers the error chain net/http actually returns.
func TestRetry_TLSVerificationFailuresNotRetried(t *testing.T) {
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{}`))
	}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0) // the failed handshakes are the point
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{}`))
	}))
	defer plainSrv.Close()
	trusting := tlsSrv.Client() // trusts the test CA, whose cert names 127.0.0.1 and example.com only

	cases := []struct {
		name   string
		url    string
		client *http.Client
	}{
		{"unknown_authority", tlsSrv.URL, &http.Client{}},
		{"hostname_mismatch", strings.Replace(tlsSrv.URL, "127.0.0.1", "localhost", 1), trusting},
		{"http_server_on_https_url", strings.Replace(plainSrv.URL, "http://", "https://", 1), &http.Client{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(Config{ServerURL: tc.url, Org: "o", ClientName: "c", Key: testRSAKey(t)},
				WithHTTPClient(tc.client))
			if err != nil {
				t.Fatal(err)
			}
			sleeps := recordSleeps(c)
			if _, _, err := do[map[string]any](context.Background(), c, "GET", "/nodes/x", nil); err == nil {
				t.Fatal("want a TLS error")
			}
			if len(*sleeps) != 0 {
				t.Errorf("retried a TLS verification failure %d times", len(*sleeps))
			}
		})
	}
}
