package http_client

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestValidateOutboundURLBlocksPrivateTargets(t *testing.T) {
	t.Setenv("EZPAY_ALLOW_PRIVATE_CALLBACKS", "")
	t.Setenv("EZPAY_ALLOWED_CALLBACK_HOSTS", "")
	for _, rawURL := range []string{
		"http://127.0.0.1:8080/callback",
		"http://10.0.0.1/callback",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/callback",
	} {
		if err := ValidateOutboundURL(rawURL); err == nil {
			t.Fatalf("ValidateOutboundURL(%q) = nil, want error", rawURL)
		}
	}
}

func TestValidateOutboundURLRejectsUnsafeShapes(t *testing.T) {
	for _, rawURL := range []string{
		"ftp://example.com/callback",
		"//example.com/callback",
		"http://user:pass@example.com/callback",
	} {
		if err := ValidateOutboundURL(rawURL); err == nil {
			t.Fatalf("ValidateOutboundURL(%q) = nil, want error", rawURL)
		}
	}
}

func TestValidateOutboundURLAllowsPrivateTargetsWhenExplicitlyEnabled(t *testing.T) {
	t.Setenv("EZPAY_ALLOW_PRIVATE_CALLBACKS", "true")
	if err := ValidateOutboundURL("http://127.0.0.1:8080/callback"); err != nil {
		t.Fatalf("ValidateOutboundURL with private callbacks enabled: %v", err)
	}
}

func TestAllowedCallbackHostsPermitsNamedComposeHostsWhileBlockingOtherPrivateTargets(t *testing.T) {
	t.Setenv("EZPAY_ALLOW_PRIVATE_CALLBACKS", "false")
	t.Setenv("EZPAY_ALLOWED_CALLBACK_HOSTS", " xboard , NEW-API , localhost. ")

	for _, allowedURL := range []string{
		"http://xboard/api/v1/guest/payment/notify",
		"http://XBOARD:8080/notify",
		"http://new-api:3000/api/epay/notify",
	} {
		if err := ValidateOutboundURL(allowedURL); err != nil {
			t.Fatalf("ValidateOutboundURL(%q) = %v, want nil", allowedURL, err)
		}
	}

	for _, blockedURL := range []string{
		"http://127.0.0.1:19798/dav",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5:8080/notify",
		"http://[::1]:8080/notify",
	} {
		if err := ValidateOutboundURL(blockedURL); err == nil {
			t.Fatalf("ValidateOutboundURL(%q) = nil, want blocked error", blockedURL)
		}
	}

	// Verify end-to-end dial + redirect re-validation through GetSafeHttpClient:
	// "localhost" resolves to loopback (127.0.0.1 / ::1), so it succeeds only when
	// allowlisted, while a redirect from "localhost" to raw "127.0.0.1" is rejected.
	mux := http.NewServeMux()
	mux.HandleFunc("/notify", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	port := parsed.Port()
	mux.HandleFunc("/redirect-ssrf", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:"+port+"/notify", http.StatusFound)
	})

	client := GetSafeHttpClient()
	resp, err := client.R().Get("http://localhost:" + port + "/notify")
	if err != nil {
		t.Fatalf("GetSafeHttpClient allowlisted localhost request failed: %v", err)
	}
	if resp.StatusCode() != http.StatusOK || string(resp.Body()) != "ok" {
		t.Fatalf("unexpected response status=%d body=%q", resp.StatusCode(), string(resp.Body()))
	}

	if _, err := client.R().Get("http://127.0.0.1:" + port + "/notify"); err == nil {
		t.Fatalf("expected direct 127.0.0.1 dial to be blocked when only localhost is allowlisted")
	}

	if _, err := client.R().Get("http://localhost:" + port + "/redirect-ssrf"); err == nil {
		t.Fatalf("expected redirect from allowlisted host to 127.0.0.1 to be blocked")
	}
}
