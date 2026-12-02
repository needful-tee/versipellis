package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"html"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRespondToUser(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		result string
	}{
		{name: "success", status: http.StatusOK, result: flowSuccess},
		{name: "failed", status: http.StatusBadGateway, result: flowFailed},
		{name: "error", status: http.StatusConflict, result: flowError},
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
