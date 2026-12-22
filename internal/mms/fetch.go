package mms

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	// MaxMessageBytes bounds one retrieved message. Carriers cap MMS well below it.
	MaxMessageBytes = 10 << 20

	contentType    = "application/vnd.wap.mms-message"
	requestTimeout = 60 * time.Second
	userAgent      = "Android-Mms/2.0"
)

// ErrGone reports that the MMSC no longer holds the message.
var ErrGone = errors.New("the carrier no longer has this multimedia message")

// ErrTooLarge reports a message beyond MaxMessageBytes.
var ErrTooLarge = fmt.Errorf("multimedia message is larger than %d MB", MaxMessageBytes>>20)

// Dial opens a TCP connection over one network path.
type Dial func(ctx context.Context, network, address string) (net.Conn, error)

// ParseLocation validates a content location. It comes from an SMS, so anyone
// can choose it; carrier-private addresses are legitimate, host-local ones are not.
func ParseLocation(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("multimedia message has an invalid download address")
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return nil, errors.New("multimedia message has a local download address")
	}
	if address, err := netip.ParseAddr(host); err == nil && !address.Unmap().IsGlobalUnicast() {
		return nil, errors.New("multimedia message has a local download address")
	}
	return parsed, nil
}

// Fetch downloads the message document at location.
func Fetch(ctx context.Context, dial Dial, proxy, location string) ([]byte, error) {
	if _, err := ParseLocation(location); err != nil {
		return nil, err
	}
	return roundTrip(ctx, dial, proxy, http.MethodGet, location, nil)
}

// Acknowledge tells the MMSC that a message was retrieved.
func Acknowledge(ctx context.Context, dial Dial, settings Settings, document []byte) error {
	_, err := roundTrip(ctx, dial, settings.Proxy, http.MethodPost, settings.MMSC, document)
	return err
}

func roundTrip(ctx context.Context, dial Dial, proxy, method, target string, body []byte) ([]byte, error) {
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true, TLSHandshakeTimeout: 15 * time.Second}
	if proxy != "" {
		transport.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: proxy})
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return errors.New("too many redirects")
			}
			_, err := ParseLocation(request.URL.String())
			return err
		},
	}
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "*/*, "+contentType)
	request.Header.Set("User-Agent", userAgent)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone:
		return nil, fmt.Errorf("%w (HTTP %d)", ErrGone, response.StatusCode)
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return nil, fmt.Errorf("MMSC returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxMessageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read multimedia message: %w", err)
	}
	if len(data) > MaxMessageBytes {
		return nil, ErrTooLarge
	}
	return data, nil
}
