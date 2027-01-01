package dispatcher

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testAppKey generates an RSA private key in the PKCS#1 PEM form GitHub issues
// App keys in.
func testAppKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

// decodeJWTSegment decodes one base64url JWT segment into v.
func decodeJWTSegment(t *testing.T, segment string, v any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		t.Fatalf("decoding JWT segment %q: %v", segment, err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decoding JWT segment %q: %v", raw, err)
	}
}

func TestGitHubAppJWTCarriesTheAppIdAndAnExpiryWithinTenMinutes(t *testing.T) {
	key, pemKey := testAppKey(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	token, err := githubAppJWT("5097147", pemKey, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d segments, want three", len(parts))
	}
	var header struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	decodeJWTSegment(t, parts[0], &header)
	if header.Alg != "RS256" || header.Typ != "JWT" {
		t.Fatalf("header = %+v, want RS256 JWT", header)
	}
	var claims struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}
	decodeJWTSegment(t, parts[1], &claims)
	if claims.Iss != "5097147" {
		t.Fatalf("iss = %q, want the app id 5097147", claims.Iss)
	}
	if claims.Exp <= now.Unix() || claims.Exp > now.Add(10*time.Minute).Unix() {
		t.Fatalf("exp = %d, want within ten minutes of %d", claims.Exp, now.Unix())
	}
	if claims.Iat != now.Unix()-60 {
		t.Fatalf("iat = %d, want 60s before now %d for clock drift", claims.Iat, now.Unix())
	}
	if claims.Exp-claims.Iat > 600 {
		t.Fatalf("exp - iat = %ds, want at most GitHub's 600s", claims.Exp-claims.Iat)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("the JWT signature does not verify with the App key: %v", err)
	}
}

func TestParseAppPrivateKeyReadsPKCS1AndPKCS8(t *testing.T) {
	key, pkcs1 := testAppKey(t)
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER})
	for name, encoded := range map[string][]byte{"PKCS#1": pkcs1, "PKCS#8": pkcs8} {
		t.Run(name, func(t *testing.T) {
			got, err := parseAppPrivateKey(encoded)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(key) {
				t.Fatal("parsed a different key")
			}
		})
	}
}

func TestParseAppPrivateKeyRejectsNonPEMAndNonRSA(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		encoded []byte
		wantErr string
	}{
		"not PEM": {
			encoded: []byte("not a private key"),
			wantErr: "not a PEM block",
		},
		"malformed DER": {
			encoded: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not DER")}),
			wantErr: "parsing the GitHub App private key",
		},
		"not an RSA key": {
			encoded: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}),
			wantErr: "*ecdsa.PrivateKey",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseAppPrivateKey(tt.encoded); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("parseAppPrivateKey = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestGitHubAppJWTReportsAnUnusableKey(t *testing.T) {
	if _, err := githubAppJWT("5097147", []byte("not a private key"), time.Now()); err == nil {
		t.Fatal("signed a JWT with an unusable key")
	}
}

func TestGitHubAppJWTReportsASigningFailure(t *testing.T) {
	_, pemKey := testAppKey(t)
	fail := func(io.Reader, *rsa.PrivateKey, crypto.Hash, []byte) ([]byte, error) {
		return nil, errors.New("entropy unavailable")
	}
	_, err := signGitHubAppJWT("5097147", pemKey, time.Now(), fail)
	if err == nil || !strings.Contains(err.Error(), "signing the App JWT") {
		t.Fatalf("err = %v, want the signing failure reported", err)
	}
}

func TestInstallationTokenExchangesTheAppJWTForAnInstallationToken(t *testing.T) {
	_, pemKey := testAppKey(t)
	var gotAuth, gotTokenAuth, gotBody string
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/octo/installation":
			gotAuth = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, `{"id":42,"permissions":{"contents":"write","metadata":"read","workflows":"write"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			gotTokenAuth = r.Header.Get("Authorization")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			gotBody = string(body)
			_, _ = io.WriteString(w, `{"token":"ghs_installation","expires_at":"2026-12-20T13:00:00Z"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	got, err := (GitHub{Endpoint: srv.URL, Token: "personal-token", Client: srv.Client()}).
		InstallationToken(context.Background(), "5097147", "octo", pemKey)
	if err != nil {
		t.Fatal(err)
	}
	if got != "ghs_installation" {
		t.Fatalf("token = %q, want the installation token", got)
	}
	if calls != 2 {
		t.Fatalf("made %d calls, want the installation lookup and the token mint", calls)
	}
	if !strings.HasPrefix(gotAuth, "Bearer ") || !strings.Contains(gotAuth, ".") {
		t.Fatalf("lookup Authorization = %q, want a bearer JWT", gotAuth)
	}
	if gotTokenAuth != gotAuth {
		t.Fatalf("token mint Authorization = %q, want the lookup's JWT %q", gotTokenAuth, gotAuth)
	}
	if strings.Contains(gotAuth, "personal-token") {
		t.Fatal("the installation exchange used the personal token instead of the JWT")
	}
	jwt := strings.TrimPrefix(gotAuth, "Bearer ")
	var claims struct {
		Iss string `json:"iss"`
	}
	decodeJWTSegment(t, strings.Split(jwt, ".")[1], &claims)
	if claims.Iss != "5097147" {
		t.Fatalf("JWT iss = %q, want 5097147", claims.Iss)
	}
	if want := `{"permissions":{"contents":"write","metadata":"read"}}`; gotBody != want {
		t.Fatalf("token request = %s, want %s: every permission but Workflows", gotBody, want)
	}
}

func TestInstallationTokenReportsAFailedExchange(t *testing.T) {
	_, pemKey := testAppKey(t)
	for name, tt := range map[string]struct {
		lookupStatus int
		lookupBody   string
		tokenStatus  int
		tokenBody    string
		want         string
		tokenCalls   int
	}{
		"the installation lookup is refused": {
			lookupStatus: http.StatusUnauthorized,
			lookupBody:   `{"message":"Bad credentials"}`,
			want:         "401",
		},
		"the installation reply is not JSON": {
			lookupStatus: http.StatusOK,
			lookupBody:   `not-json`,
			want:         "decoding the GitHub App token reply",
		},
		"the installation reply is over the size bound": {
			lookupStatus: http.StatusOK,
			lookupBody:   `{"id":42,"pad":"` + strings.Repeat("x", maxAppTokenReplyBytes) + `"}`,
			tokenStatus:  http.StatusOK,
			tokenBody:    `{"token":"should-not-be-read"}`,
			want:         "decoding the GitHub App token reply",
		},
		"the lookup names no installation": {
			lookupStatus: http.StatusOK,
			lookupBody:   `{}`,
			want:         "names no id",
		},
		"the token mint is refused": {
			lookupStatus: http.StatusOK,
			lookupBody:   `{"id":42,"permissions":{"contents":"write","workflows":"write"}}`,
			tokenStatus:  http.StatusForbidden,
			tokenBody:    `{"message":"Resource not accessible by integration"}`,
			want:         "create an installation token",
			tokenCalls:   1,
		},
		"the token reply is over the size bound": {
			lookupStatus: http.StatusOK,
			lookupBody:   `{"id":42,"permissions":{"contents":"write","workflows":"write"}}`,
			tokenStatus:  http.StatusOK,
			tokenBody:    `{"token":"ghs_too_large","pad":"` + strings.Repeat("x", maxAppTokenReplyBytes) + `"}`,
			want:         "decoding the GitHub App token reply",
			tokenCalls:   1,
		},
		"the token reply names no token": {
			lookupStatus: http.StatusOK,
			lookupBody:   `{"id":42,"permissions":{"contents":"write","workflows":"write"}}`,
			tokenStatus:  http.StatusOK,
			tokenBody:    `{}`,
			want:         "names no token",
			tokenCalls:   1,
		},
		"an installation that holds only Workflows": {
			lookupStatus: http.StatusOK,
			lookupBody:   `{"id":42,"permissions":{"workflows":"write"}}`,
			want:         "names no permissions",
		},
	} {
		t.Run(name, func(t *testing.T) {
			tokenCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/users/octo/installation":
					w.WriteHeader(tt.lookupStatus)
					_, _ = io.WriteString(w, tt.lookupBody)
				case "/app/installations/42/access_tokens":
					tokenCalls++
					w.WriteHeader(tt.tokenStatus)
					_, _ = io.WriteString(w, tt.tokenBody)
				default:
					t.Errorf("unexpected path %q", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			got, err := (GitHub{Endpoint: srv.URL, Client: srv.Client()}).
				InstallationToken(context.Background(), "5097147", "octo", pemKey)
			if err == nil || got != "" || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("InstallationToken = %q, %v, want an error containing %q", got, err, tt.want)
			}
			if tokenCalls != tt.tokenCalls {
				t.Fatalf("token endpoint called %d times, want %d", tokenCalls, tt.tokenCalls)
			}
		})
	}
}

// errorTransport fails the named request in order and delegates the rest.
type errorTransport struct {
	failAt int
	calls  int
	err    error
	next   http.RoundTripper
}

func (t *errorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls++
	if t.calls == t.failAt {
		return nil, t.err
	}
	return t.next.RoundTrip(req)
}

func TestInstallationTokenReportsATransportFailure(t *testing.T) {
	_, pemKey := testAppKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/users/octo/installation" {
			_, _ = io.WriteString(w, `{"id":42,"permissions":{"contents":"write","workflows":"write"}}`)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	for name, tt := range map[string]struct {
		failAt int
		want   string
	}{
		"the installation lookup is unreachable": {
			failAt: 1,
			want:   "read the installation of octo",
		},
		"the token mint is unreachable": {
			failAt: 2,
			want:   "create an installation token for octo",
		},
	} {
		t.Run(name, func(t *testing.T) {
			transport := &errorTransport{failAt: tt.failAt, err: errors.New("connection reset"), next: http.DefaultTransport}
			_, err := (GitHub{Endpoint: srv.URL, Client: &http.Client{Transport: transport}}).
				InstallationToken(context.Background(), "5097147", "octo", pemKey)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "connection reset") {
				t.Fatalf("err = %v, want %q wrapping the transport failure", err, tt.want)
			}
			if transport.calls != tt.failAt {
				t.Fatalf("made %d requests, want %d", transport.calls, tt.failAt)
			}
		})
	}
}

func TestPollStillRunsChecksWithAnEmptyAllowlist(t *testing.T) {
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	runs := &fakeChecksRuns{runs: []UnsettledRun{{ID: "run-1", PRURL: checksPR, StartedAt: checksAt.Add(-time.Hour)}}}
	gh := &fakeChecksGitHub{commits: agentThenOwner(), required: []string{"go", "web"}, outcome: CheckGreen}
	d.Checks = ChecksDeps{Runs: runs, GitHub: gh, Branch: "main"}
	if _, err := Poll(context.Background(), d, Config{}); err != nil {
		t.Fatal(err)
	}
	if gh.commitCalls != 1 {
		t.Fatalf("checks read GitHub %d times with an empty allowlist, want 1", gh.commitCalls)
	}
}
