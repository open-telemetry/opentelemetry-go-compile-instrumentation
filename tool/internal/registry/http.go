// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"io"
	"net"
	"net/http"
	"time"

	"go.opentelemetry.io/otelc/tool/ex"
)

const (
	// MaxJSONBytes caps downloaded registry/catalog JSON payloads at 10 MiB.
	MaxJSONBytes int64 = 10 << 20
	// MaxBundleBytes caps downloaded .sigstore.json bundles at 1 MiB.
	MaxBundleBytes int64 = 1 << 20

	defaultHTTPTimeout = 15 * time.Second
	defaultDialTimeout = 10 * time.Second
	// Matches stdlib's 10s TLS handshake timeout; set explicitly in case http.DefaultTransport was overridden.
	defaultTLSHandshakeTimeout = 10 * time.Second
	maxRedirects               = 5
	httpsScheme                = "https"
)

var (
	ErrNotFound        = ex.New("resource not found (HTTP 404)")
	ErrCatalogNotFound = ex.New("registry catalog not found (HTTP 404)")
	ErrNotModified     = ex.New("not modified (HTTP 304)")
)

// NewHardenedHTTPClient returns an http.Client with explicit timeouts,
// proxy support, redirect limits, and HTTPS-to-HTTP downgrade protection.
func NewHardenedHTTPClient() *http.Client {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		}
	}
	transport.DialContext = (&net.Dialer{
		Timeout: defaultDialTimeout,
	}).DialContext
	transport.TLSHandshakeTimeout = defaultTLSHandshakeTimeout

	return &http.Client{
		Transport: transport,
		Timeout:   defaultHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return ex.Newf("stopped after %d redirects", maxRedirects)
			}
			if len(via) > 0 && via[len(via)-1].URL.Scheme == httpsScheme && req.URL.Scheme != httpsScheme {
				return ex.Newf("refusing HTTPS to %q redirect downgrade to %q", req.URL.Scheme, req.URL.Redacted())
			}
			return nil
		},
	}
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, ex.Wrap(err)
	}
	if int64(len(data)) > limit {
		return nil, ex.Newf("response exceeds maximum allowed size of %d bytes", limit)
	}
	return data, nil
}

// FetchBytes downloads up to limit bytes from rawURL using client.
// When etag is non-empty, it sends If-None-Match and returns ErrNotModified on HTTP 304.
func FetchBytes(
	ctx context.Context,
	client *http.Client,
	rawURL string,
	limit int64,
	etag string,
) ([]byte, string, error) {
	if client == nil {
		return nil, "", ex.New("http client must not be nil")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", ex.Wrapf(err, "creating request for %q", rawURL)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", ex.Wrapf(err, "fetching %q", rawURL)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		body, readErr := readBounded(resp.Body, limit)
		if readErr != nil {
			return nil, "", ex.Wrapf(readErr, "reading %q", rawURL)
		}
		return body, resp.Header.Get("ETag"), nil
	case http.StatusNotModified:
		return nil, "", ErrNotModified
	case http.StatusNotFound:
		return nil, "", ErrNotFound
	default:
		return nil, "", ex.Newf("unexpected HTTP status %d from %q", resp.StatusCode, rawURL)
	}
}
