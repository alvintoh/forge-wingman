package dispatcher

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	// appJWTLifetime keeps a GitHub App JWT inside GitHub's ten-minute ceiling:
	// nine minutes from now leaves a minute of margin, and the issue time is
	// backdated a minute so clock skew does not make it look issued in the future.
	appJWTLifetime = 9 * time.Minute
	appJWTBackdate = time.Minute
	// maxAppTokenReplyBytes bounds the two token-exchange replies, each of which
	// carries an installation id or a token.
	maxAppTokenReplyBytes = 64 << 10
)

// githubAppJWT signs the RS256 JWT that authenticates appID to GitHub with the
// App's PEM-encoded RSA private key.
func githubAppJWT(appID string, key []byte, now time.Time) (string, error) {
	return signGitHubAppJWT(appID, key, now, rsa.SignPKCS1v15)
}

// signGitHubAppJWT signs the claims with the App's private key, letting the
// caller supply the RSA signer so a signing failure can be exercised.
func signGitHubAppJWT(appID string, key []byte, now time.Time, sign func(io.Reader, *rsa.PrivateKey, crypto.Hash, []byte) ([]byte, error)) (string, error) {
	priv, err := parseAppPrivateKey(key)
	if err != nil {
		return "", err
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	// The claims hold only a string and two integers, so marshalling cannot fail.
	claims, _ := json.Marshal(struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
	}{
		Iss: appID,
		Iat: now.Add(-appJWTBackdate).Unix(),
		Exp: now.Add(appJWTLifetime).Unix(),
	})
	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := sign(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("signing the App JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// parseAppPrivateKey reads a PEM-encoded RSA private key in PKCS#1 or PKCS#8
// form, the two shapes GitHub App keys are issued in.
func parseAppPrivateKey(key []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(key)
	if block == nil {
		return nil, errors.New("the GitHub App private key is not a PEM block")
	}
	if priv, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return priv, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing the GitHub App private key: %w", err)
	}
	priv, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the GitHub App private key is %T, not an RSA private key", parsed)
	}
	return priv, nil
}

// InstallationToken signs the App's JWT with key and exchanges it for an
// installation access token for owner's installation, found with the JWT
// through GET /users/{owner}/installation. The token holds the installation's
// permissions except Workflows and expires within the hour; the caller mints a
// fresh one on the next poll and never stores it.
func (g GitHub) InstallationToken(ctx context.Context, appID, owner string, key []byte) (string, error) {
	jwt, err := githubAppJWT(appID, key, time.Now())
	if err != nil {
		return "", err
	}
	installationURL := fmt.Sprintf("%s/users/%s/installation", g.endpoint(), url.PathEscape(owner))
	res, err := g.doWithToken(ctx, jwt, http.MethodGet, installationURL, nil,
		fmt.Sprintf("read the installation of %s", owner))
	if err != nil {
		return "", err
	}
	var installation struct {
		ID          int64             `json:"id"`
		Permissions map[string]string `json:"permissions"`
	}
	err = decodeAppTokenReply(res.Body, &installation)
	_ = res.Body.Close()
	if err != nil {
		return "", err
	}
	if installation.ID == 0 {
		return "", fmt.Errorf("the installation of %s names no id", owner)
	}
	// A token that names no permissions carries every one the App holds, and only a run's push may
	// carry Workflows.
	delete(installation.Permissions, "workflows")
	if len(installation.Permissions) == 0 {
		return "", fmt.Errorf("the installation of %s names no permissions", owner)
	}
	// A map of strings, so marshalling cannot fail.
	body, _ := json.Marshal(map[string]any{"permissions": installation.Permissions})
	tokenURL := fmt.Sprintf("%s/app/installations/%d/access_tokens", g.endpoint(), installation.ID)
	res, err = g.doWithToken(ctx, jwt, http.MethodPost, tokenURL, bytes.NewReader(body),
		fmt.Sprintf("create an installation token for %s", owner))
	if err != nil {
		return "", err
	}
	var token struct {
		Token string `json:"token"`
	}
	err = decodeAppTokenReply(res.Body, &token)
	_ = res.Body.Close()
	if err != nil {
		return "", err
	}
	if token.Token == "" {
		return "", fmt.Errorf("the installation token reply for %s names no token", owner)
	}
	return token.Token, nil
}

// decodeAppTokenReply decodes one token-exchange reply within its bound.
func decodeAppTokenReply(body io.Reader, into any) error {
	if err := json.NewDecoder(io.LimitReader(body, maxAppTokenReplyBytes)).Decode(into); err != nil {
		return fmt.Errorf("decoding the GitHub App token reply: %w", err)
	}
	return nil
}
