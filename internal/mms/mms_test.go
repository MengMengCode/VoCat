package mms

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestForIMSI(t *testing.T) {
	for imsi, mmsc := range map[string]string{
		"310260123456789": "http://mms.msg.eng.t-mobile.com/mms/wapenc",
		"310410123456789": "http://mmsc.mobile.att.net",
		"460001234567890": "http://mmsc.monternet.com",
	} {
		settings := ForIMSI(imsi)
		if len(settings) == 0 || settings[0].MMSC != mmsc || settings[0].APN == "" {
			t.Errorf("ForIMSI(%s) = %+v, want %s first", imsi, settings, mmsc)
		}
	}
	if settings := ForIMSI("999991234567890"); settings != nil {
		t.Fatalf("unknown network = %+v", settings)
	}
}

func TestParseLocation(t *testing.T) {
	for _, valid := range []string{"http://mmsc4:8002/x/", "http://10.0.0.1/a", "https://mms.example.com/?T=1"} {
		if _, err := ParseLocation(valid); err != nil {
			t.Errorf("%s: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"", "file:///etc/passwd", "http://localhost/", "http://127.0.0.1/", "http://[::1]/", "http://[::ffff:127.0.0.1]/",
		"http://169.254.169.254/latest", "http://user:pw@mms.example/", "http://0.0.0.0/",
	} {
		if _, err := ParseLocation(invalid); err == nil {
			t.Errorf("%q was accepted", invalid)
		}
	}
}

// dialTo sends every connection to the test server, as a carrier route would.
func dialTo(server *httptest.Server) Dial {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
}

func TestFetch(t *testing.T) {
	var absolute bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		absolute = r.URL.IsAbs()
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, "document")
		case "/local":
			http.Redirect(w, r, "http://127.0.0.1/secret", http.StatusFound)
		case "/large":
			_, _ = io.WriteString(w, strings.Repeat("x", MaxMessageBytes+1))
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, dial := context.Background(), dialTo(server)

	if data, err := Fetch(ctx, dial, "", "http://mmsc4/ok"); err != nil || string(data) != "document" || absolute {
		t.Fatalf("direct fetch = %q, %v, proxied=%v", data, err, absolute)
	}
	if data, err := Fetch(ctx, dial, "10.0.0.172:80", "http://mmsc4/ok"); err != nil || string(data) != "document" || !absolute {
		t.Fatalf("proxied fetch = %q, %v, proxied=%v", data, err, absolute)
	}
	if _, err := Fetch(ctx, dial, "", "http://mmsc4/missing"); !errors.Is(err, ErrGone) {
		t.Fatalf("missing = %v", err)
	}
	if _, err := Fetch(ctx, dial, "", "http://mmsc4/large"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("large = %v", err)
	}
	for _, path := range []string{"local", "busy"} {
		if _, err := Fetch(ctx, dial, "", "http://mmsc4/"+path); err == nil || errors.Is(err, ErrGone) {
			t.Fatalf("%s = %v", path, err)
		}
	}
}
