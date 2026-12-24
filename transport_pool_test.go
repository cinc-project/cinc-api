package cinc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

func poolTestClient(t testing.TB, url string, opts ...Option) *Client {
	t.Helper()
	key, err := LoadKeyFile("testdata/test_key.pem")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(Config{ServerURL: url, Org: "o", ClientName: "c", Key: key}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Go keeps two idle connections per host by default, so most of the parallel
// transfers would each end by closing a connection the next one needs.
func TestDefaultClient_KeepsAConnectionPerTransfer(t *testing.T) {
	a := poolTestClient(t, "https://chef.example.com")
	tr, ok := a.transferClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", a.transferClient.Transport)
	}
	if tr.MaxIdleConnsPerHost < maxParallelTransfers {
		t.Errorf("MaxIdleConnsPerHost = %d, want at least %d", tr.MaxIdleConnsPerHost, maxParallelTransfers)
	}
	if a.httpClient.Transport != a.transferClient.Transport {
		t.Error("API calls and transfers use different connection pools")
	}
	// One pool for the process, so building many clients strands no sockets.
	if b := poolTestClient(t, "https://chef.example.com"); b.httpClient.Transport != a.httpClient.Transport {
		t.Error("two default clients do not share a connection pool")
	}
	if n := http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost; n != 0 {
		t.Errorf("http.DefaultTransport was modified: MaxIdleConnsPerHost = %d", n)
	}
	// The TLS options copy the default transport, pool size included.
	c := poolTestClient(t, "https://chef.example.com", WithRootCAs(x509.NewCertPool()))
	if n := c.transferClient.Transport.(*http.Transport).MaxIdleConnsPerHost; n < maxParallelTransfers {
		t.Errorf("WithRootCAs: MaxIdleConnsPerHost = %d, want at least %d", n, maxParallelTransfers)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A program that has replaced or tuned http.DefaultTransport keeps its choice.
func TestDefaultClient_RespectsDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })

	http.DefaultTransport = roundTripperFunc(nil)
	if c := poolTestClient(t, "https://chef.example.com"); c.httpClient.Transport != nil {
		t.Errorf("custom RoundTripper: Transport = %T, want nil (http.DefaultTransport)", c.httpClient.Transport)
	}

	tuned := original.(*http.Transport).Clone()
	tuned.MaxIdleConnsPerHost = 3
	http.DefaultTransport = tuned
	if c := poolTestClient(t, "https://chef.example.com"); c.httpClient.Transport != nil {
		t.Errorf("tuned transport: Transport = %T, want nil (http.DefaultTransport)", c.httpClient.Transport)
	}

	replaced := original.(*http.Transport).Clone()
	replaced.MaxIdleConns = 7
	http.DefaultTransport = replaced
	c := poolTestClient(t, "https://chef.example.com")
	if tr, ok := c.httpClient.Transport.(*http.Transport); !ok || tr.MaxIdleConns != 7 {
		t.Errorf("replaced transport: Transport = %#v, want a copy of the replacement", c.httpClient.Transport)
	}
}

// Settings made in place on http.DefaultTransport must hold for clients built
// afterwards, even once an earlier client has caused the copy to be made: a
// stale copy would bypass the program's proxy or TLS policy.
func TestDefaultClient_HonorsInPlaceDefaultTransportChanges(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, net.ErrClosed }
	for name, change := range map[string]func(*http.Transport){
		"proxy":       func(tr *http.Transport) { tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy:3128"}) },
		"no proxy":    func(tr *http.Transport) { tr.Proxy = nil },
		"dialer":      func(tr *http.Transport) { tr.DialContext = dial },
		"TLS dialer":  func(tr *http.Transport) { tr.DialTLSContext = dial },
		"TLS config":  func(tr *http.Transport) { tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13} },
		"TLS setting": func(tr *http.Transport) { tr.TLSClientConfig.RootCAs = x509.NewCertPool() },
	} {
		t.Run(name, func(t *testing.T) {
			tr := original.(*http.Transport).Clone()
			if tr.TLSClientConfig == nil {
				tr.TLSClientConfig = &tls.Config{}
			}
			http.DefaultTransport = tr
			if c := poolTestClient(t, "https://chef.example.com"); c.httpClient.Transport == nil {
				t.Fatal("unchanged transport: no pooled copy was used")
			}
			change(tr)
			if c := poolTestClient(t, "https://chef.example.com"); c.httpClient.Transport != nil {
				t.Errorf("Transport = %T, want nil (the live http.DefaultTransport)", c.httpClient.Transport)
			}
		})
	}
}

// The caller's own client is used as it is.
func TestWithHTTPClient_PoolIsTheCallers(t *testing.T) {
	c := poolTestClient(t, "https://chef.example.com", WithHTTPClient(&http.Client{}))
	if c.transferClient.Transport != nil {
		t.Errorf("Transport = %T, want the caller's nil", c.transferClient.Transport)
	}
}

func BenchmarkDownloadFiles(b *testing.B) {
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("log 'hi'\n"))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c := poolTestClient(b, srv.URL, WithRootCAs(pool))
	var cb Cookbook
	for i := range 300 {
		cb.AllFilesManifest = append(cb.AllFilesManifest, CookbookFileRef{Path: fmt.Sprintf("files/f%d", i), URL: srv.URL})
	}
	for b.Loop() {
		if err := c.Cookbooks.DownloadFiles(context.Background(), &cb, b.TempDir()); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(conns.Load())/float64(b.N), "conns/op")
}
