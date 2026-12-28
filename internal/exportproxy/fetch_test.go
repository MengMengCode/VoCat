package exportproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestValidateFetchURL(t *testing.T) {
	for _, value := range []string{"https://example.com/", " https://example.com:8443/a?b=c ", "HTTPS://example.com"} {
		if _, err := ValidateFetchURL(value); err != nil {
			t.Errorf("ValidateFetchURL(%q) = %v", value, err)
		}
	}
	for _, value := range []string{"", "example.com", "http://example.com/", "ftp://example.com", "https://", "https://user:pass@example.com/", "https://example.com/" + strings.Repeat("a", fetchMaxURLLength)} {
		if _, err := ValidateFetchURL(value); err == nil {
			t.Errorf("ValidateFetchURL(%q) accepted an invalid URL", value)
		}
	}
}

func TestFetchWithTransport(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })
	mux.HandleFunc("/large", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 3*MaxFetchBytes)) })
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok", http.StatusFound) })
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) })
	mux.HandleFunc("/downgrade", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+r.Host+"/ok", http.StatusFound)
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()

	for _, test := range []struct {
		path      string
		wantBytes int64
		wantError string
	}{
		{path: "/ok", wantBytes: 5},
		{path: "/large", wantBytes: MaxFetchBytes},
		{path: "/redirect", wantBytes: 5},
		{path: "/loop", wantError: "too many redirects"},
		{path: "/downgrade", wantError: "must use HTTPS"},
		{path: "/missing", wantError: "HTTP 404"},
	} {
		transport := server.Client().Transport.(*http.Transport).Clone()
		result, err := fetchWithTransport(context.Background(), server.URL+test.path+"?token=secret", transport)
		if test.wantError != "" {
			if err == nil || !strings.Contains(err.Error(), test.wantError) || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s: error = %v, want %q without the query", test.path, err, test.wantError)
			}
			continue
		}
		if err != nil || result.BodyBytes != test.wantBytes || result.StatusCode != http.StatusOK || result.Host != "127.0.0.1" {
			t.Errorf("%s: result = %+v, error = %v", test.path, result, err)
		}
	}
}

// A reachable server must not be contacted when the cellular interface is gone.
func TestFetchURLNeverFallsBackToTheDefaultRoute(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("interface binding is Linux-only")
	}
	contacted := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { contacted = true }))
	defer server.Close()
	if _, err := FetchURL(context.Background(), "vocat-missing0", server.URL); err == nil || contacted {
		t.Fatalf("error = %v, contacted = %t", err, contacted)
	}
	if _, err := FetchURL(context.Background(), " ", server.URL); err == nil {
		t.Fatal("empty interface was accepted")
	}
}
