package system

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"opsagi/pkg/config"
)

const (
	// defaultHTTPClientTimeout is the fallback timeout when no config is provided.
	defaultHTTPClientTimeout = 10 * time.Minute
)

func getHostname() string {
	hn, err := os.Hostname()
	if err != nil {
		return ""
	}

	return hn
}

func GetSystemCertPool(cfg *config.Config) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("failed to get system cert pool: %w", err)
	}

	if cfg.ExternalSSLCAPath != "" {
		ca, err := os.ReadFile(cfg.ExternalSSLCAPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read external CA certificate: %w", err)
		}

		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("failed to append external CA certificate to pool")
		}
	}

	return pool, nil
}

func GetHTTPClient(cfg *config.Config) (*http.Client, error) {
	var httpClient *http.Client

	if cfg == nil {
		return &http.Client{
			Timeout: defaultHTTPClientTimeout,
		}, nil
	}

	rootCAPool, err := GetSystemCertPool(cfg)
	if err != nil {
		return nil, err
	}

	// Convert timeout from config (in seconds) to time.Duration
	// 0 = no timeout (unlimited), >0 = timeout in seconds
	// Default value (600) is automatically set in config.go via envDefault:"600" tag
	// when HTTP_CLIENT_TIMEOUT environment variable is not set
	timeout := max(time.Duration(cfg.HTTPClientTimeout)*time.Second, 0)

	if cfg.ProxyURL != "" {
		httpClient = &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				Proxy: func(req *http.Request) (*url.URL, error) {
					return url.Parse(cfg.ProxyURL)
				},
				TLSClientConfig: &tls.Config{
					RootCAs:            rootCAPool,
					InsecureSkipVerify: cfg.ExternalSSLInsecure,
				},
			},
		}
	} else {
		httpClient = &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					RootCAs:            rootCAPool,
					InsecureSkipVerify: cfg.ExternalSSLInsecure,
				},
			},
		}
	}

	return httpClient, nil
}

// WithoutWholeRequestTimeout returns a client shaped exactly like client but
// without the cap http.Client.Timeout puts on a whole request.
//
// That cap ends a request at a fixed wall-clock moment -- ten minutes by default
// -- no matter what the request is doing, and it reports the end as
// context.DeadlineExceeded, which a caller cannot tell from a cancellation of its
// own. The doors hand their client straight to the vendor SDK, so the cap becomes
// the limit on a single model call: a generation that legitimately runs longer is
// killed mid-stream, and the flow is left with a task that failed for a reason
// that was not its own. Model calls are bounded by the context the agent chain
// hands them instead, which unwinds a stopped flow by cancellation it can name.
//
// CONNECT_TIMEOUT, the transport's TLS and proxy settings and the certificates
// are untouched, so a server that never answers still fails rather than holding
// the caller.
func WithoutWholeRequestTimeout(client *http.Client) *http.Client {
	if client == nil {
		return nil
	}

	shaped := *client
	shaped.Timeout = 0

	return &shaped
}
