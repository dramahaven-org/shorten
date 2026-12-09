// Package xhttp provides the shared HTTP transport used by all provider
// connectors: a mobile TLS fingerprint plus small helpers the providers need.
//
// Providers are separate modules (dramabox, dramawave), so this package is
// duplicated by `go mod` scope rather than imported across modules. Keep it
// dependency-free of provider code so it can be copied verbatim.
package xhttp

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"time"

	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// Profile names the TLS fingerprint to present.
type Profile string

const (
	// ProfileAndroid13 is OkHttp on Android 13 — what the DramaBox app uses.
	ProfileAndroid13 Profile = "okhttp4android13"
	// ProfileChrome120 is a current Chrome desktop fingerprint.
	ProfileChrome120 Profile = "chrome120"
)

func (p Profile) resolve() profiles.ClientProfile {
	switch p {
	case ProfileChrome120:
		return profiles.Chrome_120
	default:
		return profiles.Okhttp4Android13
	}
}

// Options configures the client.
type Options struct {
	Timeout time.Duration
	Profile Profile
	// InsecureSkipVerify disables certificate validation. Keep false: both
	// upstreams present valid chains.
	InsecureSkipVerify bool
	// ProxyURL routes all upstream traffic through an HTTP or SOCKS5 endpoint,
	// e.g. "socks5://127.0.0.1:1080" or "http://127.0.0.1:8080". Empty means
	// direct. Passed to tls-client's WithProxyUrl.
	ProxyURL string
}

// New builds a fingerprinting HTTP client.
func New(o Options) (tls_client.HttpClient, error) {
	if o.Timeout <= 0 {
		o.Timeout = 30 * time.Second
	}
	opts := []tls_client.HttpClientOption{
		tls_client.WithClientProfile(o.Profile.resolve()),
		tls_client.WithTimeoutSeconds(int(o.Timeout.Seconds())),
	}
	if o.InsecureSkipVerify {
		opts = append(opts, tls_client.WithInsecureSkipVerify())
	}
	if o.ProxyURL != "" {
		// Validated here rather than deferred so a typo fails at construction,
		// not on the first request inside a caller that discards errors.
		if _, err := url.Parse(o.ProxyURL); err != nil {
			return nil, fmt.Errorf("proxy url: %w", err)
		}
		opts = append(opts, tls_client.WithProxyUrl(o.ProxyURL))
	}
	c, err := tls_client.NewHttpClient(nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("build http client: %w", err)
	}
	return c, nil
}

// Default is New with sensible defaults.
func Default() (tls_client.HttpClient, error) { return New(Options{}) }

// StdClient returns a plain net/http client for non-fingerprinted endpoints
// (public web pages, CDN downloads).
func StdClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

// Ensure the tls import is used by callers that want custom TLS config.
var _ = tls.VersionTLS12
