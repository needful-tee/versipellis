package auth

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
)

const (
	flowSuccess = "Success"
	flowFailed  = "Failed"
	flowError   = "Error"
)

type pageTemplate struct {
	favicon template.URL
	css     template.CSS
	html    *template.Template
	csp     string // Content Security Policy, which allows only the inline CSS (by hash) and data URIs for images.
}

type pageData struct {
	Result  string
	Message string
	Success bool
	Favicon template.URL
	CSS     template.CSS
}

//go:embed web/favicon.ico web/result.css web/result.html
var webFiles embed.FS

// resultPage is the parsed template of the OAuth callback's response, with its CSS and favicon already inlined,
// because the webhook shuts down right after the flow completes, so the browser can't fetch them separately.
// It's initialized eagerly, so broken embedded files fail at startup, not in a callback handler
// (a panic would prevent it from reporting the flow's result, and the flow would wait forever).
var resultPage = newResultPage()

func newResultPage() *pageTemplate {
	favicon := "data:image/x-icon;base64," + base64.StdEncoding.EncodeToString(mustRead("web/favicon.ico"))
	css := mustRead("web/result.css")
	hash := sha256.Sum256(css)
	policy := []string{
		"default-src 'none'",
		fmt.Sprintf("style-src 'sha256-%s'", base64.StdEncoding.EncodeToString(hash[:])),
		"img-src data:",
		"base-uri 'none'",
		"form-action 'none'",
		"frame-ancestors 'none'",
	}

	return &pageTemplate{
		favicon: template.URL(favicon), //gosec:disable G203 // Trusted, embedded at build time.
		css:     template.CSS(css),     //gosec:disable G203 // Trusted, embedded at build time.
		html:    template.Must(template.ParseFS(webFiles, "web/result.html")),
		csp:     strings.Join(policy, "; "),
	}
}

func respondToUser(w http.ResponseWriter, status int, result, msg string) {
	payload := new(bytes.Buffer)
	contentType := "text/html; charset=utf-8"
	err := resultPage.html.Execute(payload, pageData{
		Result:  result,
		Message: msg,
		Success: result == flowSuccess,
		Favicon: resultPage.favicon,
		CSS:     resultPage.css,
	})
	if err != nil { // Should never happen, but the browser should still get a response.
		slog.Error("failed to render OAuth result page", slog.Any("error", err))
		contentType = "text/plain; charset=utf-8"
		payload.Reset()
		_, _ = fmt.Fprintf(payload, "OAuth Flow %s: %s\n", result, msg)
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", resultPage.csp)
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")

	w.WriteHeader(status)
	_, _ = payload.WriteTo(w)
}

func mustRead(name string) []byte {
	b, err := webFiles.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return b
}

// serveFavicon serves the embedded favicon to browsers that request it regardless of the result page's inline icon
// (e.g., before the page loads), instead of letting the request reach the callback handler as an invalid callback.
func serveFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFileFS(w, r, webFiles, "web/favicon.ico")
}
