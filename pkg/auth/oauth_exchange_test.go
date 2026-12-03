package auth

import (
	"bufio"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"

	"needful-t.ee/versipellis/internal/sandbox"
)

// newTestJWTSource returns a [jwtTokenSource] that is able to sign (valid, but meaningless) tokens.
func newTestJWTSource(ctx context.Context, t *testing.T, tokenURL string) *jwtTokenSource {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey() error = %v", err)
	}
	return &jwtTokenSource{
		ctx:      ctx,
		tokenURL: tokenURL,
		method:   jwt.SigningMethodEdDSA,
		claims:   map[string]any{"iss": "issuer", "sub": "subject", "aud": "audience"},
		exp:      time.Minute,
		key:      key,
	}
}

func TestJWTTokenSourceSigningError(t *testing.T) {
	t.Parallel()

	endpoint := &fakeTokenEndpoint{status: http.StatusOK, body: `{"access_token":"t0k3n"}`}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint})
	src := newTestJWTSource(ctx, t, testTokenURL)
	// An ECDSA signing method with an Ed25519 key (any other type would be rejected too).
	src.method = jwt.SigningMethodES256

	if _, err := src.Token(); err == nil {
		t.Error("jwtTokenSource.Token() error = nil, want error")
	}
	if forms, _ := endpoint.requests(); len(forms) != 0 {
		t.Errorf("token endpoint got %d requests, want none after a signing error", len(forms))
	}
}

// A missing HTTP client is a programming error, which must be reported instead of causing a panic or a default client.
func TestJWTTokenSourceWithoutHTTPClient(t *testing.T) {
	t.Parallel()

	src := newTestJWTSource(t.Context(), t, testTokenURL)
	if token, err := src.Token(); err == nil || token != nil {
		t.Errorf("jwtTokenSource.Token() = %+v, %v, want an error", token, err)
	}
}

func TestOAuthExchangeHandler(t *testing.T) {
	t.Parallel()

	const (
		state    = "test-state"
		verifier = "test-verifier"
	)

	tests := []struct {
		name         string
		query        url.Values
		rawQuery     string // Overrides query, for unparsable queries.
		pkce         bool
		tokenStatus  int
		tokenBody    string // Overrides the default response body of the token endpoint.
		wantStatus   int
		wantSignal   bool // Whether the handler reports the flow's result.
		wantOK       bool
		wantTokenSrc bool
		wantExchange bool // Whether the handler is expected to call the token endpoint.
		wantRefresh  bool // Whether the token source is expected to refresh the exchanged token.
	}{
		{
			name:       "unparsable_query",
			rawQuery:   "state=%zz",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "missing_state",
			query:      url.Values{"code": {"c0de"}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "wrong_state_with_error_does_not_abort_the_flow",
			query:      url.Values{"state": {"other"}, "error": {"access_denied"}},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "provider_error",
			query:      url.Values{"state": {state}, "error": {"access_denied"}, "error_description": {"nope"}},
			wantStatus: http.StatusBadRequest,
			wantSignal: true,
		},
		{
			name:       "missing_code",
			query:      url.Values{"state": {state}},
			wantStatus: http.StatusBadRequest,
			wantSignal: true,
		},
		{
			name:         "exchange_failure",
			query:        url.Values{"state": {state}, "code": {"c0de"}},
			tokenStatus:  http.StatusBadRequest,
			wantStatus:   http.StatusBadGateway,
			wantSignal:   true,
			wantExchange: true,
		},
		{
			name:         "success",
			query:        url.Values{"state": {state}, "code": {"c0de"}},
			tokenStatus:  http.StatusOK,
			wantStatus:   http.StatusOK,
			wantSignal:   true,
			wantOK:       true,
			wantTokenSrc: true,
			wantExchange: true,
		},
		{
			name:         "success_with_pkce",
			query:        url.Values{"state": {state}, "code": {"c0de"}},
			pkce:         true,
			tokenStatus:  http.StatusOK,
			wantStatus:   http.StatusOK,
			wantSignal:   true,
			wantOK:       true,
			wantTokenSrc: true,
			wantExchange: true,
		},
		{
			// Expires within the expiry margin of [oauth2.Token.Valid], so the first use refreshes it.
			name:         "expiring_token_is_refreshed",
			query:        url.Values{"state": {state}, "code": {"c0de"}},
			tokenStatus:  http.StatusOK,
			tokenBody:    `{"access_token":"t0k3n","token_type":"Bearer","expires_in":1,"refresh_token":"r3fr3sh"}`,
			wantStatus:   http.StatusOK,
			wantSignal:   true,
			wantOK:       true,
			wantTokenSrc: true,
			wantExchange: true,
			wantRefresh:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			body := `{"error":"invalid_grant"}`
			if tt.tokenStatus == http.StatusOK {
				body = `{"access_token":"t0k3n","token_type":"Bearer","expires_in":3600}`
			}
			// The token URL is never contacted: only the flow's client can reach the fake endpoint.
			endpoint := &fakeTokenEndpoint{status: tt.tokenStatus, body: cmp.Or(tt.tokenBody, body)}
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint})

			c := &Config{
				oauthState: state,
				oauthConfig: &oauth2.Config{
					ClientID:     "id",
					ClientSecret: "secret",
					Endpoint:     oauth2.Endpoint{TokenURL: testTokenURL},
				},
			}
			if tt.pkce {
				c.oauthVerifier = verifier
			}

			ow := c.newOAuthWebhook(ctx, testCallbackAddr)
			handler := ow.exchangeHandler(ctx, c)
			target := "/?" + cmp.Or(tt.rawQuery, tt.query.Encode())
			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))

			page := followRedirect(t, ow, rec)
			if page.Code != tt.wantStatus {
				t.Errorf("result page status = %d, want %d", page.Code, tt.wantStatus)
			}
			if page.Body.Len() == 0 {
				t.Error("result page body is empty, want a message for the user")
			}
			if o := ow.outcome.Load(); o != nil && (o.msg == "" || !strings.Contains(page.Body.String(), o.msg+".")) {
				t.Errorf("result page doesn't show the flow's message %q", o.msg)
			}
			select {
			case got := <-ow.result:
				if !tt.wantSignal {
					t.Errorf("handler reported a result (%v), want none", got)
				} else if got != tt.wantOK {
					t.Errorf("handler result = %v, want %v", got, tt.wantOK)
				}
			default:
				if tt.wantSignal {
					t.Error("handler didn't report a result")
				}
			}
			if (c.oauthTokenSrc != nil) != tt.wantTokenSrc {
				t.Errorf("Config.oauthTokenSrc set = %v, want %v", c.oauthTokenSrc != nil, tt.wantTokenSrc)
			}

			// A duplicate callback (e.g., a reloaded browser page) must never complete the flow again, even after the
			// flow returned and cleared its parsed config details, and it must not block: there's no result reader.
			formsBefore, _ := endpoint.requests()
			srcBefore := c.oauthTokenSrc
			c.oauthConfig = nil
			dup := httptest.NewRecorder()
			handler(dup, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
			if loc := dup.Header().Get("Location"); !strings.HasPrefix(loc, errorPath+"?") {
				t.Errorf("duplicate callback redirected to %q, want a rejection", loc)
			}
			wantDupStatus := tt.wantStatus
			if tt.wantSignal {
				wantDupStatus = http.StatusConflict
			}
			if page := followRedirect(t, ow, dup); page.Code != wantDupStatus {
				t.Errorf("duplicate callback's result page status = %d, want %d", page.Code, wantDupStatus)
			}
			formsAfter, _ := endpoint.requests()
			if len(ow.result) > 0 || c.oauthTokenSrc != srcBefore || len(formsAfter) != len(formsBefore) {
				t.Error("duplicate callback reported a result, replaced the token source, or exchanged its code")
			}

			forms, _ := endpoint.requests()
			if (len(forms) > 0) != tt.wantExchange {
				t.Fatalf("token endpoint got %d requests, want any: %v", len(forms), tt.wantExchange)
			}
			if !tt.wantExchange {
				return
			}
			if got := forms[0].Get("code"); got != "c0de" {
				t.Errorf("token request code = %q, want %q", got, "c0de")
			}
			wantVerifier := ""
			if tt.pkce {
				wantVerifier = verifier
			}
			if got := forms[0].Get("code_verifier"); got != wantVerifier {
				t.Errorf("token request code_verifier = %q, want %q", got, wantVerifier)
			}
			if !tt.wantTokenSrc {
				return
			}

			// A valid token must be reused, and an expiring one must be refreshed through the flow's client.
			tok, err := c.oauthTokenSrc.Token(t.Context())
			if err != nil || tok.AccessToken != "t0k3n" {
				t.Errorf("token source Token() = %+v, %v, want an access token", tok, err)
			}
			forms, _ = endpoint.requests()
			wantReqs := 1
			if tt.wantRefresh {
				wantReqs = 2
			}
			if len(forms) != wantReqs {
				t.Fatalf("token endpoint got %d requests, want %d", len(forms), wantReqs)
			}
			if tt.wantRefresh {
				if got := forms[1].Get("refresh_token"); got != "r3fr3sh" {
					t.Errorf("token refresh request refresh_token = %q, want %q", got, "r3fr3sh")
				}
			}
		})
	}
}

// The callback's response must reach the browser even when the code exchange takes as long as it's allowed to,
// i.e. the server's write deadline (which starts when the request arrives) must outlast [RequestTimeout]. Otherwise,
// the browser gets a connection error instead of the failure message, or the success message after a slow exchange.
func TestOAuthWebhookRespondsAfterSlowExchange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		delay         time.Duration
		err           error
		clientTimeout time.Duration
		wantStatus    int
		wantResult    bool
		wantTime      time.Duration
	}{
		{
			name:       "stalled_exchange",
			delay:      time.Hour,
			wantStatus: http.StatusGatewayTimeout,
			wantTime:   RequestTimeout,
		},
		{
			// The component's HTTP client timeout applies to each attempt, and [oauth2.Config.Exchange] makes
			// a second attempt with the other client authentication style, but they all end within [RequestTimeout].
			name:          "stalled_exchange_with_client_timeout",
			delay:         time.Hour,
			clientTimeout: time.Second,
			wantStatus:    http.StatusGatewayTimeout,
			wantTime:      2 * time.Second,
		},
		{
			// E.g., a socket's own deadline, which isn't a [context.DeadlineExceeded].
			name:       "socket_deadline_exceeded",
			err:        fmt.Errorf("read tcp: %w", os.ErrDeadlineExceeded),
			wantStatus: http.StatusGatewayTimeout,
		},
		{
			name:       "unreachable_identity_provider",
			err:        errors.New("connection refused by the test"),
			wantStatus: http.StatusBadGateway,
		},
		{
			// Longer than the callback's read and write timeouts, but within the exchange's.
			name:       "slow_successful_exchange",
			delay:      RequestTimeout - time.Second,
			wantStatus: http.StatusOK,
			wantResult: true,
			wantTime:   RequestTimeout - time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				const state = "test-state"
				ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{
					Transport: slowTokenTransport{delay: tt.delay, err: tt.err}, Timeout: tt.clientTimeout,
				})
				c := &Config{
					oauthState: state,
					oauthConfig: &oauth2.Config{
						ClientID:     "id",
						ClientSecret: "secret",
						Endpoint:     oauth2.Endpoint{TokenURL: testTokenURL},
					},
				}
				ow := c.newOAuthWebhook(ctx, testCallbackAddr)
				ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
				go func() { _ = ow.Serve(ln) }()
				defer ow.shutdown(ctx)

				client, server := net.Pipe()
				defer client.Close()
				ln.conns <- server
				start := time.Now()
				go func() {
					_, _ = io.WriteString(client, "GET /?state="+state+"&code=c0de HTTP/1.1\r\nHost: localhost\r\n\r\n")
				}()

				br := bufio.NewReader(client)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("browser didn't receive a response from the callback: %v", err)
				}
				if elapsed := time.Since(start); elapsed != tt.wantTime {
					t.Errorf("callback responded after %v, want %v", elapsed, tt.wantTime)
				}
				_, _ = io.Copy(io.Discard, resp.Body) // So the connection can be reused for the result page.
				_ = resp.Body.Close()
				if got := <-ow.result; got != tt.wantResult {
					t.Errorf("handler result = %v, want %v", got, tt.wantResult)
				}
				loc := resp.Header.Get("Location")
				if resp.StatusCode != http.StatusSeeOther || loc == "" {
					t.Fatalf("callback status = %d, Location = %q, want a redirection", resp.StatusCode, loc)
				}

				// The browser follows the redirection on the same connection.
				go func() { _, _ = io.WriteString(client, "GET "+loc+" HTTP/1.1\r\nHost: localhost\r\n\r\n") }()
				page, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("browser didn't receive the result page: %v", err)
				}
				defer page.Body.Close()
				if page.StatusCode != tt.wantStatus {
					t.Errorf("result page status = %d, want %d", page.StatusCode, tt.wantStatus)
				}
				if body, err := io.ReadAll(page.Body); err != nil || len(body) == 0 {
					t.Errorf("result page body = %q, %v, want a message for the user", body, err)
				}
			})
		})
	}
}

// slowTokenTransport is an [http.RoundTripper] for a token endpoint that responds with a valid token after the
// delay (or fails with err, if it's set), unless the request's context ends first, without any network I/O
// (so it works in [synctest] bubbles).
type slowTokenTransport struct {
	delay time.Duration
	err   error
}

func (s slowTokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-time.After(s.delay):
	case <-r.Context().Done():
		return nil, r.Context().Err() //nolint:wrapcheck // Test helper.
	}
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"access_token":"t0k3n","token_type":"Bearer","expires_in":3600}`)),
		Request:    r,
	}, nil
}

// Concurrent duplicate callbacks (e.g., a page reloaded while the code exchange is still in progress) must complete
// the flow exactly once, without blocking. Run with -race: a non-atomic claim is reported as a data race.
func TestOAuthExchangeHandlerConcurrentDuplicates(t *testing.T) {
	t.Parallel()

	const (
		state      = "test-state"
		duplicates = 10
	)

	endpoint := &fakeTokenEndpoint{status: http.StatusOK, body: `{"access_token":"t0k3n","token_type":"Bearer"}`}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint})
	c := &Config{
		oauthState: state,
		oauthConfig: &oauth2.Config{
			ClientID:     "id",
			ClientSecret: "secret",
			Endpoint:     oauth2.Endpoint{TokenURL: testTokenURL},
		},
	}
	ow := c.newOAuthWebhook(ctx, testCallbackAddr)
	handler := ow.exchangeHandler(ctx, c)
	target := "/?" + url.Values{"state": {state}, "code": {"c0de"}}.Encode()

	// All the handlers are released at once, to maximize their overlap.
	start := make(chan struct{})
	locations := make(chan string, duplicates)
	var wg sync.WaitGroup
	for range duplicates {
		wg.Go(func() {
			<-start
			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
			locations <- rec.Header().Get("Location")
		})
	}
	close(start)

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(RequestTimeout):
		t.Fatal("handlers are still blocked, want all of them to return without a result reader")
	}

	close(locations)
	completed := 0
	for loc := range locations {
		switch {
		case loc == successPath:
			completed++
		case strings.HasPrefix(loc, errorPath+"?"):
		default:
			t.Errorf("handler redirected to %q, want %q or a rejection", loc, successPath)
		}
	}
	if completed != 1 {
		t.Errorf("%d handlers completed the flow, want exactly 1", completed)
	}
	if len(ow.result) != 1 || !<-ow.result {
		t.Error("handlers didn't report exactly one successful result")
	}
	if forms, _ := endpoint.requests(); len(forms) != 1 {
		t.Errorf("token endpoint got %d requests, want the code to be exchanged exactly once", len(forms))
	}
}

func TestExchangeJWT(t *testing.T) {
	t.Parallel()

	// An optional OpenID Connect (OIDC) ID token, which is parsed but not verified.
	idJWT, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "user"}).SignedString([]byte("hmac"))
	if err != nil {
		t.Fatalf("jwt.Token.SignedString() error = %v", err)
	}
	okBody := `{"access_token":"t0k3n","token_type":"Bearer","expires_in":3600,"custom":"extra","id_token":"` + idJWT + `"}`
	// Only the default client's case needs a real server, and [httptest.NewServer] panics if it can't listen.
	serverURL := testTokenURL
	if sandbox.CheckLoopback(t) == nil {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okBody)
		}))
		t.Cleanup(server.Close)
		serverURL = server.URL
	}

	tests := []struct {
		name     string
		tokenURL string
		client   *http.Client
		loopback bool // Whether the case needs real loopback TCP.
		wantErr  bool
		wantCode string // The parsed OAuth error code (RFC 6749 §5.2), if any.
	}{
		{
			name:     "real_client",
			tokenURL: serverURL,
			client:   &http.Client{Timeout: RequestTimeout},
			loopback: true,
		},
		{
			name:     "expires_in_as_string",
			tokenURL: testTokenURL,
			client: &http.Client{Transport: &fakeTokenEndpoint{
				status: http.StatusOK, body: strings.Replace(okBody, `"expires_in":3600`, `"expires_in":"3600"`, 1),
			}},
		},
		{
			name:     "invalid_url",
			tokenURL: "https://example.com/\x7f", //gosec:disable G101 // URL, not a credential.
			client:   &http.Client{Transport: failingTransport{}},
			wantErr:  true,
		},
		{
			name:     "oauth_error_with_400_status",
			tokenURL: testTokenURL,
			client: &http.Client{Transport: &fakeTokenEndpoint{
				status: http.StatusBadRequest, body: `{"error":"invalid_grant","error_description":"JWT expired"}`,
			}},
			wantErr:  true,
			wantCode: "invalid_grant",
		},
		{
			name:     "oauth_error_with_401_status",
			tokenURL: testTokenURL,
			client: &http.Client{
				Transport: &fakeTokenEndpoint{status: http.StatusUnauthorized, body: `{"error":"invalid_client"}`},
			},
			wantErr:  true,
			wantCode: "invalid_client",
		},
		{
			name:     "oauth_error_with_200_status",
			tokenURL: testTokenURL,
			client:   &http.Client{Transport: &fakeTokenEndpoint{status: http.StatusOK, body: `{"error":"invalid_scope"}`}},
			wantErr:  true,
			wantCode: "invalid_scope",
		},
		{
			name:     "400_status_without_oauth_error",
			tokenURL: testTokenURL,
			client:   &http.Client{Transport: &fakeTokenEndpoint{status: http.StatusBadRequest, body: "Bad Request"}},
			wantErr:  true,
		},
		{
			name:     "401_status_with_valid_token",
			tokenURL: testTokenURL,
			client:   &http.Client{Transport: &fakeTokenEndpoint{status: http.StatusUnauthorized, body: okBody}},
			wantErr:  true,
		},
		{
			name:     "300_status_with_valid_token",
			tokenURL: testTokenURL,
			client:   &http.Client{Transport: &fakeTokenEndpoint{status: http.StatusMultipleChoices, body: okBody}},
			wantErr:  true,
		},
		{
			name:     "403_status_with_oauth_error_is_not_parsed",
			tokenURL: testTokenURL,
			client: &http.Client{
				Transport: &fakeTokenEndpoint{status: http.StatusForbidden, body: `{"error":"access_denied"}`},
			},
			wantErr: true,
		},
		{
			name:     "invalid_json_response",
			tokenURL: testTokenURL,
			client:   &http.Client{Transport: &fakeTokenEndpoint{status: http.StatusOK, body: "not json"}},
			wantErr:  true,
		},
		{
			name:     "trailing_data_after_json_response",
			tokenURL: testTokenURL,
			client:   &http.Client{Transport: &fakeTokenEndpoint{status: http.StatusOK, body: okBody + "{}"}},
			wantErr:  true,
		},
		{
			name:     "response_at_size_limit",
			tokenURL: testTokenURL,
			client: &http.Client{
				Transport: &fakeTokenEndpoint{status: http.StatusOK, body: padJSON(okBody, maxTokenResponseSize)},
			},
		},
		{
			name:     "response_over_size_limit",
			tokenURL: testTokenURL,
			client: &http.Client{
				Transport: &fakeTokenEndpoint{status: http.StatusOK, body: padJSON(okBody, maxTokenResponseSize+1)},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if tt.loopback {
				sandbox.RequireLoopback(t)
			}

			src := newTestJWTSource(t.Context(), t, tt.tokenURL)
			token, id, err := src.exchangeJWT(tt.client)
			if (err != nil) != tt.wantErr {
				t.Fatalf("exchangeJWT() error = %v, wantErr %v", err, tt.wantErr)
			}
			if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok != (tt.wantCode != "") {
				t.Errorf("exchangeJWT() error = %v, want an OAuth error response: %v", err, tt.wantCode != "")
			} else if ok && retrieveErr.ErrorCode != tt.wantCode {
				t.Errorf("exchangeJWT() OAuth error code = %q, want %q", retrieveErr.ErrorCode, tt.wantCode)
			}
			if tt.wantErr {
				if token != nil || id != nil {
					t.Errorf("exchangeJWT() = %+v, %+v, want nil tokens", token, id)
				}
				return
			}

			if token.AccessToken != "t0k3n" || token.TokenType != "Bearer" || token.ExpiresIn != 3600 {
				t.Errorf("exchangeJWT() token = %+v, want the token from the response", token)
			}
			if remaining := time.Until(token.Expiry); remaining <= 59*time.Minute || remaining > time.Hour {
				t.Errorf("exchangeJWT() token expires in %v, want about 1 hour", remaining)
			}
			if got := token.Extra("custom"); got != "extra" {
				t.Errorf("exchangeJWT() token extra field = %v, want %q", got, "extra")
			}
			if id == nil {
				t.Fatal("exchangeJWT() ID token = nil, want the parsed OIDC ID token")
			}
			if sub, err := id.Claims.GetSubject(); err != nil || sub != "user" {
				t.Errorf("exchangeJWT() ID token subject = %q, %v, want %q", sub, err, "user")
			}
		})
	}
}

// padJSON appends trailing whitespace to a JSON payload, so it's still valid but has exactly the given size.
func padJSON(payload string, size int) string {
	return payload + strings.Repeat(" ", size-len(payload))
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused by the test")
}

func TestExchangeJWTRetries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		steps        []int
		ctxTimeout   time.Duration
		wantErr      bool
		wantRequests int
		wantElapsed  time.Duration // Total fake time spent waiting between attempts.
	}{
		{
			name:         "success_without_retries",
			steps:        []int{http.StatusOK},
			wantRequests: 1,
		},
		{
			name:         "server_error_then_success",
			steps:        []int{http.StatusServiceUnavailable, http.StatusOK},
			wantRequests: 2,
			wantElapsed:  jwtRetryDelay,
		},
		{
			name:         "nonstandard_server_error_then_success",
			steps:        []int{524, http.StatusOK}, // Cloudflare's "A Timeout Occurred".
			wantRequests: 2,
			wantElapsed:  jwtRetryDelay,
		},
		{
			name:         "network_error_then_success",
			steps:        []int{stepNetworkError, http.StatusOK},
			wantRequests: 2,
			wantElapsed:  jwtRetryDelay,
		},
		{
			name:         "unreadable_body_then_success",
			steps:        []int{stepUnreadableBody, http.StatusOK},
			wantRequests: 2,
			wantElapsed:  jwtRetryDelay,
		},
		{
			name:         "throttled_until_attempts_exhausted",
			steps:        []int{http.StatusTooManyRequests},
			wantErr:      true,
			wantRequests: jwtMaxAttempts,
			wantElapsed:  (jwtMaxAttempts - 1) * jwtRetryDelay, // No delay after the last attempt.
		},
		{
			name:         "oauth_error_is_not_retried",
			steps:        []int{http.StatusBadRequest},
			wantErr:      true,
			wantRequests: 1,
		},
		{
			name:         "unreadable_oauth_error_is_not_retried",
			steps:        []int{-http.StatusBadRequest},
			wantErr:      true,
			wantRequests: 1,
		},
		{
			name:         "not_implemented_is_not_retried",
			steps:        []int{http.StatusNotImplemented},
			wantErr:      true,
			wantRequests: 1,
		},
		{
			name:         "unlisted_client_error_is_not_retried",
			steps:        []int{http.StatusPreconditionFailed},
			wantErr:      true,
			wantRequests: 1,
		},
		{
			name:         "nonstandard_server_error_is_not_retried",
			steps:        []int{525}, // Cloudflare's "SSL Handshake Failed".
			wantErr:      true,
			wantRequests: 1,
		},
		{
			name:         "invalid_status_is_not_retried",
			steps:        []int{999},
			wantErr:      true,
			wantRequests: 1,
		},
		{
			name:         "request_timeout_then_success",
			steps:        []int{http.StatusRequestTimeout, http.StatusOK},
			wantRequests: 2,
			wantElapsed:  jwtRetryDelay,
		},
		{
			name:         "unlisted_server_error_then_success",
			steps:        []int{http.StatusInsufficientStorage, http.StatusOK},
			wantRequests: 2,
			wantElapsed:  jwtRetryDelay,
		},
		{
			name:         "context_canceled_during_backoff",
			steps:        []int{http.StatusServiceUnavailable},
			ctxTimeout:   500 * time.Millisecond,
			wantErr:      true,
			wantRequests: 1,
			wantElapsed:  500 * time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				tr := &scriptedTransport{steps: tt.steps}
				ctx := t.Context()
				if tt.ctxTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.ctxTimeout)
					defer cancel()
				}

				src := newTestJWTSource(ctx, t, testTokenURL)
				start := time.Now()
				token, _, err := src.exchangeJWT(&http.Client{Transport: tr})
				elapsed := time.Since(start)

				if (err != nil) != tt.wantErr {
					t.Errorf("exchangeJWT() error = %v, wantErr %v", err, tt.wantErr)
				}
				if !tt.wantErr && (token == nil || token.AccessToken == "") {
					t.Errorf("exchangeJWT() token = %+v, want an access token", token)
				}
				if got := tr.requests(); got != tt.wantRequests {
					t.Errorf("token endpoint got %d requests, want %d", got, tt.wantRequests)
				}
				if elapsed != tt.wantElapsed {
					t.Errorf("exchangeJWT() returned after %v, want %v", elapsed, tt.wantElapsed)
				}
			})
		})
	}
}

// roundTripFunc adapts a function to an [http.RoundTripper], for token endpoints that need custom behavior.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// If the identity provider rejects the client authentication of a token request, the other
// style (client credentials in the form instead of the header) is tried once, and a style
// that worked is reused. If both are rejected, the credentials aren't sent anymore.
func TestJWTTokenSourceAuthStyleFallback(t *testing.T) {
	t.Parallel()

	const (
		styleHeader = "header" // Client credentials in the "Authorization" header.
		styleParams = "params" // Client credentials in the form.
		stylePlain  = "plain"  // No client credentials.
	)
	tests := []struct {
		name       string
		noSecret   bool
		accepts    string // The only client authentication style that the endpoint accepts, if any.
		errCode    string // The OAuth error code of rejections.
		wantFirst  []string
		wantSecond []string
		wantErr    bool
	}{
		{
			name:       "header_style_accepted",
			accepts:    styleHeader,
			wantFirst:  []string{styleHeader},
			wantSecond: []string{styleHeader},
		},
		{
			name:       "params_style_accepted_after_fallback_is_reused",
			accepts:    styleParams,
			errCode:    "invalid_client",
			wantFirst:  []string{styleHeader, styleParams},
			wantSecond: []string{styleParams},
		},
		{
			name:       "fallback_after_invalid_request",
			accepts:    styleParams,
			errCode:    "invalid_request",
			wantFirst:  []string{styleHeader, styleParams},
			wantSecond: []string{styleParams},
		},
		{
			name:       "fallback_after_unauthorized_client",
			accepts:    styleParams,
			errCode:    "unauthorized_client",
			wantFirst:  []string{styleHeader, styleParams},
			wantSecond: []string{styleParams},
		},
		{
			// A failed fallback restores the original style, in case the rejection was temporary.
			name:       "failed_fallback_keeps_the_original_style",
			errCode:    "invalid_client",
			wantFirst:  []string{styleHeader, styleParams},
			wantSecond: []string{styleHeader, styleParams},
			wantErr:    true,
		},
		{
			name:       "other_oauth_errors_are_not_retried",
			accepts:    styleParams,
			errCode:    "invalid_grant",
			wantFirst:  []string{styleHeader},
			wantSecond: []string{styleHeader},
			wantErr:    true,
		},
		{
			name:       "public_client_is_not_retried",
			noSecret:   true,
			errCode:    "invalid_client",
			wantFirst:  []string{stylePlain},
			wantSecond: []string{stylePlain},
			wantErr:    true,
		},
		{
			name:       "public_client_accepted",
			noSecret:   true,
			accepts:    stylePlain,
			wantFirst:  []string{stylePlain},
			wantSecond: []string{stylePlain},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var styles []string
			endpoint := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				_ = r.ParseForm() // Missing fields are detected by the style checks below.
				style := stylePlain
				switch {
				case r.Header.Get("Authorization") != "":
					style = styleHeader
				case r.PostForm.Get("client_secret") != "":
					style = styleParams
				}
				mu.Lock()
				styles = append(styles, style)
				mu.Unlock()

				status, body := http.StatusOK, `{"access_token":"t0k3n","token_type":"Bearer","expires_in":3600}`
				if style != tt.accepts {
					status, body = http.StatusUnauthorized, `{"error":"`+tt.errCode+`"}`
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint})
			src := newTestJWTSource(ctx, t, testTokenURL)
			src.clientID = "id"
			if !tt.noSecret {
				src.clientSecret = "secret"
			}

			for i, want := range [][]string{tt.wantFirst, tt.wantSecond} {
				mu.Lock()
				styles = nil
				mu.Unlock()

				if _, err := src.Token(); (err != nil) != tt.wantErr {
					t.Errorf("jwtTokenSource.Token() #%d error = %v, wantErr %v", i+1, err, tt.wantErr)
				}
				mu.Lock()
				got := slices.Clone(styles)
				mu.Unlock()
				if !slices.Equal(got, want) {
					t.Errorf("jwtTokenSource.Token() #%d client authentication styles = %v, want %v", i+1, got, want)
				}
			}
		})
	}
}

// When both client authentication styles are rejected, the error of the first attempt is kept (and comes first),
// because the other server's complaint is usually about the style itself, not the actual problem (e.g., a wrong secret).
func TestJWTTokenSourceAuthStyleFallbackKeepsFirstError(t *testing.T) {
	t.Parallel()

	endpoint := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, status := `{"error":"invalid_request","error_description":"second"}`, http.StatusBadRequest
		if _, _, ok := r.BasicAuth(); ok {
			body, status = `{"error":"invalid_client","error_description":"first"}`, http.StatusUnauthorized
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint})
	src := newTestJWTSource(ctx, t, testTokenURL)
	src.clientID, src.clientSecret = "id", "secret"

	_, err := src.Token()
	if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); !ok || retrieveErr.ErrorCode != "invalid_client" {
		t.Errorf("jwtTokenSource.Token() error = %v, want the first attempt's invalid_client error", err)
	}
	if src.authStyle != oauth2.AuthStyleInHeader {
		t.Errorf("jwtTokenSource.Token() left authStyle = %v, want the original style restored", src.authStyle)
	}
}

// Once a client authentication style has worked, it's final: a later rejection is reported
// as it is, without retrying the other style, because it can't be a style mismatch anymore.
func TestJWTTokenSourceAuthStyleIsFinalAfterSuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		acceptsIn bool // Whether the endpoint accepts the client credentials in the form instead of the header.
		successes int  // How many requests succeed before the endpoint starts rejecting all of them.
	}{
		{name: "header_once", successes: 1},
		{name: "header_twice", successes: 2}, // Catches a flag that toggles instead of staying set.
		{name: "header_three_times", successes: 3},
		{name: "params_once", acceptsIn: true, successes: 1},
		{name: "params_twice", acceptsIn: true, successes: 2},
		{name: "params_three_times", acceptsIn: true, successes: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var requests, accepted int
			endpoint := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				_ = r.ParseForm()
				inHeader := r.Header.Get("Authorization") != ""
				status, body := http.StatusUnauthorized, `{"error":"invalid_client"}`
				if accepted < tt.successes && inHeader == !tt.acceptsIn {
					accepted++
					status, body = http.StatusOK, `{"access_token":"t0k3n","token_type":"Bearer","expires_in":3600}`
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint})
			src := newTestJWTSource(ctx, t, testTokenURL)
			src.clientID, src.clientSecret = "id", "secret"

			for i := range tt.successes {
				if _, err := src.Token(); err != nil {
					t.Fatalf("jwtTokenSource.Token() #%d error = %v", i+1, err)
				}
			}
			before := requests
			if _, err := src.Token(); err == nil {
				t.Fatal("jwtTokenSource.Token() after the endpoint started rejecting: error = nil, want an error")
			}
			if got := requests - before; got != 1 {
				t.Errorf("rejected Token() sent %d requests, want 1 (no fallback after a success)", got)
			}
		})
	}
}

// Tokens never expire immediately or never at all: a missing, invalid, or non-positive "expires_in" is replaced
// by a default lifetime, and enormous ones are clamped. Otherwise, the token would be requested again for every
// use (or never refreshed), because [oauth2.Token.Valid] treats an already-expired token as invalid.
func TestExchangeJWTTokenLifetime(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		expiresIn string // A JSON member (with a leading comma) to add to the token response, or empty.
		want      time.Duration
	}{
		{"seconds", `,"expires_in":120`, 2 * time.Minute},
		{"numeric_string", `,"expires_in":" 120 "`, 2 * time.Minute},
		{"one_hour", `,"expires_in":3600`, time.Hour},
		{"longer_than_the_default", `,"expires_in":86400`, 24 * time.Hour},
		{"longer_numeric_string", `,"expires_in":"86400"`, 24 * time.Hour},
		{"clamped_number", `,"expires_in":10000000000`, time.Duration(maxExpiresIn) * time.Second},
		{"clamped_max_int", `,"expires_in":9223372036854775807`, time.Duration(maxExpiresIn) * time.Second},
		{"clamped_float", `,"expires_in":1e30`, time.Duration(maxExpiresIn) * time.Second},
		{"clamped_numeric_string", `,"expires_in":"9223372036854775807"`, time.Duration(maxExpiresIn) * time.Second},
		{"clamped_out_of_range_string", `,"expires_in":"99999999999999999999"`, time.Duration(maxExpiresIn) * time.Second},
		{"missing", ``, time.Hour},
		{"zero", `,"expires_in":0`, time.Hour},
		{"negative_float", `,"expires_in":-1e30`, time.Hour},
		{"negative", `,"expires_in":-5`, time.Hour},
		{"fraction_below_one_second", `,"expires_in":0.5`, time.Hour},
		{"min_int_string", `,"expires_in":"-9223372036854775808"`, time.Hour},
		{"min_int", `,"expires_in":-9223372036854775808`, time.Hour},
		{"negative_out_of_range_string", `,"expires_in":"-99999999999999999999"`, time.Hour},
		{"zero_string", `,"expires_in":"0"`, time.Hour},
		{"invalid_string", `,"expires_in":"soon"`, time.Hour},
		{"invalid_type", `,"expires_in":true`, time.Hour},
		{"null", `,"expires_in":null`, time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			endpoint := &fakeTokenEndpoint{status: http.StatusOK, body: `{"access_token":"t0k3n"` + tt.expiresIn + `}`}
			src := newTestJWTSource(t.Context(), t, testTokenURL)
			token, _, err := src.exchangeJWT(&http.Client{Transport: endpoint})
			if err != nil {
				t.Fatalf("jwtTokenSource.exchangeJWT() error = %v", err)
			}

			if !token.Valid() {
				t.Error("jwtTokenSource.exchangeJWT() token is expired as soon as it's issued")
			}
			if remaining := time.Until(token.Expiry); remaining > tt.want || remaining < tt.want-5*time.Second {
				t.Errorf("jwtTokenSource.exchangeJWT() token expires in %v, want about %v", remaining, tt.want)
			}
		})
	}
}

// Each generated token must have its own unique ID and timestamps, because identity providers may reject replays.
func TestJWTTokenSourceGeneratesUniqueTokens(t *testing.T) {
	t.Parallel()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey() error = %v", err)
	}
	endpoint := &fakeTokenEndpoint{status: http.StatusOK, body: `{"access_token":"t0k3n","token_type":"Bearer"}`}
	src := &jwtTokenSource{
		ctx:      context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: endpoint}),
		tokenURL: testTokenURL,
		method:   jwt.SigningMethodEdDSA,
		claims:   map[string]any{"iss": "issuer", "sub": "subject", "aud": "audience", "jti": "static"},
		exp:      time.Minute,
		key:      key,
	}

	const tokens = 3
	for range tokens {
		if _, err := src.Token(); err != nil {
			t.Fatalf("jwtTokenSource.Token() error = %v", err)
		}
	}

	forms, _ := endpoint.requests()
	if len(forms) != tokens {
		t.Fatalf("token endpoint got %d requests, want %d", len(forms), tokens)
	}
	ids := make(map[string]bool)
	for i, form := range forms {
		claims := jwt.MapClaims{}
		if _, err := jwt.ParseWithClaims(form.Get("assertion"), claims, func(*jwt.Token) (any, error) {
			return key.Public(), nil
		}, jwt.WithValidMethods([]string{"EdDSA"})); err != nil {
			t.Fatalf("token request %d has an invalid JWT assertion: %v", i+1, err)
		}

		jti, _ := claims["jti"].(string)
		if jti == "" || jti == "static" || ids[jti] {
			t.Errorf("token request %d JWT jti claim = %q, want a new unique ID", i+1, jti)
		}
		ids[jti] = true
		iat, _ := claims.GetIssuedAt()
		exp, _ := claims.GetExpirationTime()
		if iat == nil || exp == nil || exp.Sub(iat.Time) != time.Minute {
			t.Errorf("token request %d JWT iat = %v and exp = %v, want a %v lifetime", i+1, iat, exp, time.Minute)
		}
	}
}

// Each token request attempt is capped by [RequestTimeout], even if the component's HTTP client has no timeout.
func TestJWTTokenSourceRequestTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		src := newTestJWTSource(t.Context(), t, testTokenURL)

		start := time.Now()
		_, _, err := src.exchangeJWT(&http.Client{Transport: slowTokenTransport{delay: time.Hour}})
		if err == nil {
			t.Fatal("jwtTokenSource.exchangeJWT() error = nil, want an error")
		}
		// Timeouts are retried, like any other failure to get a response.
		want := jwtMaxAttempts*RequestTimeout + (jwtMaxAttempts-1)*jwtRetryDelay
		if elapsed := time.Since(start); elapsed != want {
			t.Errorf("jwtTokenSource.exchangeJWT() returned after %v, want %v", elapsed, want)
		}
	})
}

func TestJWTTokenSourceSignsEachAttempt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		tr := &scriptedTransport{steps: []int{http.StatusServiceUnavailable, stepNetworkError, http.StatusOK}}
		src := newTestJWTSource(t.Context(), t, testTokenURL)
		if _, _, err := src.exchangeJWT(&http.Client{Transport: tr}); err != nil {
			t.Fatalf("jwtTokenSource.exchangeJWT() error = %v", err)
		}

		assertions := tr.assertions()
		if len(assertions) != 3 {
			t.Fatalf("token endpoint got %d requests, want 3", len(assertions))
		}
		ids := make(map[string]bool)
		for i, assertion := range assertions {
			claims := jwt.MapClaims{}
			if _, _, err := jwt.NewParser().ParseUnverified(assertion, claims); err != nil {
				t.Fatalf("token request %d has an invalid JWT assertion: %v", i+1, err)
			}
			jti, _ := claims["jti"].(string)
			if jti == "" || ids[jti] {
				t.Errorf("token request %d JWT jti claim = %q, want a new unique ID", i+1, jti)
			}
			ids[jti] = true
		}
		if assertions[0] == assertions[1] || assertions[1] == assertions[2] {
			t.Error("retried token requests reused a signed JWT, want a newly signed one in each")
		}
	})
}

// TestRetryable must be kept in sync with TestRetryable in the http package, which has its own copy of the policy.
func TestRetryable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		status int
		want   bool
	}{
		// Not errors, redirections and unlisted client errors.
		{0, false}, // No response at all.
		{http.StatusContinue, false},
		{http.StatusOK, false},
		{http.StatusNoContent, false},
		{http.StatusMovedPermanently, false},
		{http.StatusNotModified, false},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
		{http.StatusGone, false},
		{http.StatusPreconditionFailed, false},
		{http.StatusRequestEntityTooLarge, false},
		{http.StatusMisdirectedRequest, false},
		{http.StatusUnprocessableEntity, false},
		{http.StatusFailedDependency, false},
		{http.StatusPreconditionRequired, false},
		{http.StatusRequestHeaderFieldsTooLarge, false},
		{499, false}, // The last status before the server errors.
		{600, false}, // Not a valid HTTP status class: only 5xx codes may be retried.
		{999, false}, // Used by some sites to block clients (e.g., LinkedIn), so retrying it is pointless.

		// The allow-list of retryable client errors.
		{http.StatusRequestTimeout, true},
		{http.StatusConflict, true},
		{http.StatusLocked, true},
		{http.StatusTooEarly, true},
		{http.StatusTooManyRequests, true},

		// The deny-list of non-retryable server errors.
		{http.StatusNotImplemented, false},
		{http.StatusHTTPVersionNotSupported, false},
		{http.StatusVariantAlsoNegotiates, false},
		{http.StatusLoopDetected, false},
		{http.StatusNotExtended, false},
		{http.StatusNetworkAuthenticationRequired, false},
		{525, false}, // Cloudflare's "SSL Handshake Failed".
		{526, false}, // Cloudflare's "Invalid SSL Certificate".

		// All the other server errors are retryable, whether they're standard or not.
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusGatewayTimeout, true},
		{http.StatusInsufficientStorage, true},
		{520, true},
		{521, true},
		{522, true},
		{523, true},
		{524, true},
		{527, true},
		{529, true},
		{530, true},
		{598, true},
		{599, true},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			t.Parallel()

			if got := retryable(tt.status); got != tt.want {
				t.Errorf("retryable(%d) = %v, want %v", tt.status, got, tt.want)
			}
		})
	}
}

// scriptedTransport is an [http.RoundTripper] that responds to each request with the next step of its script,
// and repeats the last step afterwards, without any network I/O (so it works in [synctest] bubbles).
type scriptedTransport struct {
	steps []int

	mu       sync.Mutex
	calls    int
	recorded []string
}

// Special steps of [scriptedTransport], instead of HTTP status codes.
const (
	stepNetworkError = 0 // Fails to send the request.

	// Negative steps respond with the corresponding (positive) status, but with a body
	// that fails to be read (e.g., a reset connection), so -[http.StatusOK] is a 200 status.
	stepUnreadableBody = -http.StatusOK
)

func (s *scriptedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_ = r.ParseForm() // Errors only matter to the endpoint, and the tests that care assert on the results.

	s.mu.Lock()
	status := s.steps[min(s.calls, len(s.steps)-1)]
	s.calls++
	s.recorded = append(s.recorded, r.PostForm.Get("assertion"))
	s.mu.Unlock()

	switch {
	case status == stepNetworkError:
		return nil, errors.New("connection refused by the test")
	case status < 0:
		body := io.NopCloser(iotest.ErrReader(errors.New("connection reset by the test")))
		return &http.Response{StatusCode: -status, Status: http.StatusText(-status), Body: body, Request: r}, nil
	}
	body := `{"error":"temporarily_unavailable"}`
	if status == http.StatusOK {
		body = `{"access_token":"t0k3n","token_type":"Bearer","expires_in":3600}`
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

func (s *scriptedTransport) assertions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.recorded)
}

func (s *scriptedTransport) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// followRedirect checks that a callback's response redirects the browser to a result page, without any of the
// callback's parameters, and returns the result page's response, as the webhook serves it to the browser.
func followRedirect(t *testing.T, ow *oauthWebhook, rec *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("callback status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("callback Location %q parsing error = %v", rec.Header().Get("Location"), err)
	}
	if loc.IsAbs() || (loc.Path != successPath && loc.Path != failedPath && loc.Path != errorPath) {
		t.Errorf("callback Location = %q, want a result page", loc)
	}
	for k := range loc.Query() {
		if loc.Path != errorPath || k != "msg" {
			t.Errorf("callback Location = %q, want no parameters except the message for the user in %q", loc, errorPath)
		}
	}

	page := httptest.NewRecorder()
	ow.Handler.ServeHTTP(page, httptest.NewRequestWithContext(t.Context(), http.MethodGet, loc.String(), nil))
	return page
}

// Result pages are interchangeable: each one shows a valid message from its URL as a rejection of the callback
// (even after the flow completed, e.g., a duplicate callback), otherwise the flow's own outcome, if there is one,
// otherwise a "not found" page (e.g., for a page that the user opened on their own). Only the flow's outcome ends
// the shutdown wait. Valid messages are non-empty strings of up to [maxMsgLen] printable ASCII characters.
func TestOAuthWebhookResultPages(t *testing.T) {
	t.Parallel()

	var (
		success = &flowOutcome{status: http.StatusOK, msg: msgSuccess}
		failure = &flowOutcome{status: http.StatusBadGateway, msg: "Test message"}
	)
	tests := []struct {
		name       string
		outcome    *flowOutcome
		query      string
		wantStatus int
		wantText   string // The message that the page shows, if it isn't a "not found" page.
		wantShown  bool
	}{
		{name: "without_outcome_or_message", wantStatus: http.StatusNotFound},
		{name: "success", outcome: success, wantStatus: http.StatusOK, wantText: msgSuccess + ".", wantShown: true},
		{name: "failure", outcome: failure, wantStatus: http.StatusBadGateway, wantText: "Test message.", wantShown: true},
		{
			name:       "failure_with_invalid_message",
			outcome:    failure,
			query:      "msg=a%0Ab",
			wantStatus: http.StatusBadGateway,
			wantText:   "Test message.",
			wantShown:  true,
		},
		{
			name:       "rejection",
			query:      "msg=Test+message%3A+%3C%2C+%2F%2C+%7E%2C+%25",
			wantStatus: http.StatusBadRequest,
			wantText:   "Test message: &lt;, /, ~, %.", // Printable ASCII characters, with markup escaped.
		},
		{
			name:       "rejection_flow_complete",
			query:      url.Values{"msg": {msgFlowComplete}}.Encode(),
			wantStatus: http.StatusConflict,
			wantText:   msgFlowComplete + ".",
		},
		{
			name:       "rejection_after_success",
			outcome:    success,
			query:      url.Values{"msg": {msgFlowComplete}}.Encode(),
			wantStatus: http.StatusConflict,
			wantText:   msgFlowComplete + ".",
		},
		{
			name:       "rejection_after_failure",
			outcome:    failure,
			query:      url.Values{"msg": {msgInvalidCallback}}.Encode(),
			wantStatus: http.StatusBadRequest,
			wantText:   msgInvalidCallback + ".",
		},
		{
			name:       "longest_message",
			query:      "msg=" + strings.Repeat("a", maxMsgLen),
			wantStatus: http.StatusBadRequest,
			wantText:   strings.Repeat("a", maxMsgLen) + ".",
		},
		{name: "too_long_message", query: "msg=" + strings.Repeat("a", maxMsgLen+1), wantStatus: http.StatusNotFound},
		{name: "empty_message", query: "msg=", wantStatus: http.StatusNotFound},
		{name: "control_character", query: "msg=a%0Ab", wantStatus: http.StatusNotFound},
		{name: "delete_character", query: "msg=a%7Fb", wantStatus: http.StatusNotFound},
		{name: "non_ascii_character", query: "msg=caf%C3%A9", wantStatus: http.StatusNotFound},
		{name: "bidi_override", query: "msg=a%E2%80%AEb", wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		for _, page := range []string{successPath, failedPath, errorPath} {
			t.Run(tt.name+page, func(t *testing.T) {
				t.Parallel()

				ow := new(Config).newOAuthWebhook(t.Context(), testCallbackAddr)
				ow.outcome.Store(tt.outcome)
				rec := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, page+"?"+tt.query, nil)
				ow.Handler.ServeHTTP(rec, req)

				if rec.Code != tt.wantStatus {
					t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
				}
				if rec.Body.Len() == 0 {
					t.Error("response body is empty, want a message for the user")
				}
				if !strings.Contains(rec.Body.String(), tt.wantText) {
					t.Errorf("response body doesn't contain %q", tt.wantText)
				}
				select {
				case <-ow.shown:
					if !tt.wantShown {
						t.Error("webhook marked the flow's result page as shown, want it to keep waiting")
					}
				default:
					if tt.wantShown {
						t.Error("webhook didn't mark the flow's result page as shown")
					}
				}
			})
		}
	}
}
