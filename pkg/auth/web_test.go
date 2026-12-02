package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html"
	"mime"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestRespondToUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		status    int
		result    string
		wantClass string
	}{
		{name: "success", status: http.StatusOK, result: flowSuccess, wantClass: "success"},
		{name: "failed", status: http.StatusBadGateway, result: flowFailed, wantClass: "failure"},
		{name: "error", status: http.StatusConflict, result: flowError, wantClass: "failure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			respondToUser(rec, tt.status, tt.result, "Test message.")

			if rec.Code != tt.status {
				t.Errorf("status = %d, want %d", rec.Code, tt.status)
			}
			mediaType, _, err := mime.ParseMediaType(rec.Header().Get("Content-Type"))
			if err != nil || mediaType != "text/html" {
				t.Errorf("media type = %q, %v, want %q", mediaType, err, "text/html")
			}

			// The html/template package replaces unsafe values that it filtered (e.g., untyped CSS or data URIs) with this marker.
			body := rec.Body.String()
			if strings.Contains(body, "ZgotmplZ") {
				t.Error("response body contains a value that html/template filtered as unsafe")
			}
			if wantCard := `class="card ` + tt.wantClass + `"`; !strings.Contains(body, wantCard) {
				t.Errorf("response body doesn't contain %s", wantCard)
			}

			// The browser applies the inline CSS only if its hash matches the one in the Content Security Policy.
			_, rest, ok := strings.Cut(body, "<style>")
			css, _, ok2 := strings.Cut(rest, "</style>")
			if !ok || !ok2 || css == "" {
				t.Fatal("response body doesn't contain inline CSS")
			}
			hash := sha256.Sum256([]byte(css))
			wantSrc := "style-src 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'"
			if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, wantSrc) {
				t.Errorf("Content-Security-Policy = %q, want it to contain %q", csp, wantSrc)
			}

			ico, err := webFiles.ReadFile("web/favicon.ico")
			if err != nil {
				t.Fatalf("failed to read embedded favicon: %v", err)
			}
			// Attribute values may contain HTML character references (e.g., "&#43;" for "+" in base64).
			wantHref := `"data:image/x-icon;base64,` + base64.StdEncoding.EncodeToString(ico) + `"`
			if !strings.Contains(html.UnescapeString(body), wantHref) {
				t.Error("response body doesn't contain the embedded favicon as a data URI")
			}
		})
	}
}

func TestServeFavicon(t *testing.T) {
	t.Parallel()

	want, err := webFiles.ReadFile("web/favicon.ico")
	if err != nil {
		t.Fatalf("failed to read embedded favicon: %v", err)
	}
	// Requests go through the webhook's router, so this also checks that they don't reach the callback handler.
	ow := new(Config).newOAuthWebhook(t.Context(), testCallbackAddr)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			ow.Handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, "/favicon.ico", nil))

			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if got := rec.Header().Get("Content-Type"); got != "image/x-icon" {
				t.Errorf("Content-Type = %q, want %q", got, "image/x-icon")
			}
			if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(want)) {
				t.Errorf("Content-Length = %q, want %d", got, len(want))
			}
			wantBody := want
			if method == http.MethodHead {
				wantBody = nil
			}
			if !bytes.Equal(rec.Body.Bytes(), wantBody) {
				t.Errorf("body has %d bytes, want %d bytes of the embedded favicon", rec.Body.Len(), len(wantBody))
			}
		})
	}
}
