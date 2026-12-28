package exportproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// MaxFetchBytes caps the response body read by FetchURL, so a mistyped
	// download link cannot drain a prepaid data allowance.
	MaxFetchBytes = 1 << 20

	fetchTimeout      = 60 * time.Second
	fetchMaxRedirects = 4
	fetchMaxURLLength = 2048
)

// FetchResult describes a completed request without exposing the full URL,
// which may carry a token in its path or query.
type FetchResult struct {
	Host       string
	StatusCode int
	BodyBytes  int64
}

// ValidateFetchURL checks the URL without resolving its host: a lookup here
// would leave through the host's default connection instead of the modem.
func ValidateFetchURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > fetchMaxURLLength {
		return nil, fmt.Errorf("URL must contain 1-%d characters", fetchMaxURLLength)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return nil, errors.New("URL must be a valid absolute HTTPS address")
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return nil, errors.New("URL must use HTTPS")
	}
	if parsed.User != nil {
		return nil, errors.New("URL cannot contain user information")
	}
	return parsed, nil
}

// FetchURL downloads an HTTPS URL through the given cellular interface. DNS and
// TCP both use the marked, interface-bound sockets of Export Proxy and ignore
// environment proxies, so the request fails instead of falling back to Wi-Fi,
// Ethernet, or a VoWiFi tunnel.
func FetchURL(ctx context.Context, networkInterface, rawURL string) (FetchResult, error) {
	networkInterface = strings.TrimSpace(networkInterface)
	if networkInterface == "" {
		return FetchResult{}, errors.New("cellular network interface is required")
	}
	if err := platformSupported(); err != nil {
		return FetchResult{}, err
	}
	dialer := boundDialer(networkInterface)
	resolver := boundResolver(networkInterface)
	return fetchWithTransport(ctx, rawURL, &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialTarget(ctx, address, &dialer, resolver)
		},
		DisableKeepAlives: true,
		// Count and cap the bytes on the wire, not their decompressed size.
		DisableCompression: true,
	})
}

func fetchWithTransport(ctx context.Context, rawURL string, transport *http.Transport) (FetchResult, error) {
	target, err := ValidateFetchURL(rawURL)
	if err != nil {
		return FetchResult{}, err
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   fetchTimeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) > fetchMaxRedirects {
				return errors.New("too many redirects")
			}
			_, err := ValidateFetchURL(request.URL.String())
			return err
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return FetchResult{}, errors.New("URL must be a valid absolute HTTPS address")
	}
	request.Header.Set("User-Agent", "VoCat/1.0")
	response, err := client.Do(request)
	if err != nil {
		// url.Error repeats the full URL; keep only the cause.
		var requestError *url.Error
		if errors.As(err, &requestError) {
			err = requestError.Err
		}
		return FetchResult{}, fmt.Errorf("request %s: %w", target.Hostname(), err)
	}
	defer response.Body.Close()
	result := FetchResult{Host: target.Hostname(), StatusCode: response.StatusCode}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return result, fmt.Errorf("%s returned HTTP %d", target.Hostname(), response.StatusCode)
	}
	result.BodyBytes, err = io.Copy(io.Discard, io.LimitReader(response.Body, MaxFetchBytes))
	if err != nil {
		return result, fmt.Errorf("read response from %s: %w", target.Hostname(), err)
	}
	return result, nil
}
