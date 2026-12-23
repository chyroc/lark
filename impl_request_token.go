package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

// ClientAssertionProvider is the public Larksuite-compatible assertion interface.
type ClientAssertionProvider = larkcore.ClientAssertionProvider

// WithClientAssertionProvider uses client assertions to obtain tenant access tokens.
// audience must be a hostname without a scheme or path. The application ID comes
// from WithAppCredential. Provider errors are returned by authenticated requests.
func WithClientAssertionProvider(provider ClientAssertionProvider, audience string) ClientOptionFunc {
	return func(r *Lark) {
		r.clientAssertionAuth = &clientAssertionAuth{provider: provider, audience: audience}
	}
}

type clientAssertionAuth struct {
	provider ClientAssertionProvider
	audience string
	initErr  error
	mu       sync.Mutex
	tokens   map[string]cachedAssertionTenantToken
}

type cachedAssertionTenantToken struct {
	value     string
	expiresAt time.Time
}

func (a *clientAssertionAuth) initialize() {
	if a.audience == "" || strings.ContainsAny(a.audience, "/?#@ \t\r\n") {
		a.initErr = errors.New("audience must be a hostname without scheme or path")
		return
	}
	if a.initErr == nil && a.provider == nil {
		a.initErr = errors.New("client assertion provider must not be nil")
	}
	a.tokens = make(map[string]cachedAssertionTenantToken)
}

type TenantAccessTokenResponse struct {
	TokenType        string `json:"token_type"`
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	Code             int    `json:"code"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (r *Lark) getClientAssertionTenantAccessToken(ctx context.Context) (*TokenExpire, error) {
	a := r.clientAssertionAuth
	if a.initErr != nil {
		return nil, a.initErr
	}
	if r.appID == "" {
		return nil, errors.New("application ID is required for client assertion authentication")
	}
	if r.isISV {
		return nil, errors.New("client assertion authentication is only supported for self-built apps")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if token, ok := a.tokens[r.appID]; ok && time.Until(token.expiresAt) > 30*time.Second {
		return &TokenExpire{Token: token.value, Expire: int64(time.Until(token.expiresAt).Seconds())}, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := a.newTokenRequest(ctx, r.appID, form)
	if err != nil {
		return nil, err
	}
	resp, err := r.httpClient.Do(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var result TenantAccessTokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode token API response: %w", err)
	}
	if resp.StatusCode != http.StatusOK || result.Code != 0 || result.Error != "" {
		return nil, fmt.Errorf("token API failed: HTTP %d, code=%d, error=%s, description=%s",
			resp.StatusCode, result.Code, result.Error, result.ErrorDescription)
	}
	if result.AccessToken == "" {
		return nil, errors.New("token API response missing access_token")
	}
	if result.ExpiresIn > 0 {
		a.tokens[r.appID] = cachedAssertionTenantToken{
			value:     result.AccessToken,
			expiresAt: time.Now().Add(time.Duration(result.ExpiresIn) * time.Second),
		}
	}
	return &TokenExpire{Token: result.AccessToken, Expire: result.ExpiresIn}, nil
}

func (a *clientAssertionAuth) newTokenRequest(ctx context.Context, clientID string, form url.Values) (*http.Request, error) {
	token, err := a.provider.RetrieveToken(ctx, a.audience)
	if err != nil {
		return nil, err
	}
	if token == nil || token.Value == "" {
		return nil, errors.New("empty client assertion")
	}
	endpoint := "https://" + a.audience + "/oauth/v3/token"
	headers := make(http.Header)
	headers.Set("Content-Type", "application/x-www-form-urlencoded")
	if target := token.TargetInfo; target != nil {
		if target.TargetService == "" {
			return nil, errors.New("provider returned TargetInfo without TargetService")
		}
		service := target.TargetService
		if !strings.Contains(service, "://") {
			service = "https://" + service
		}
		endpoint = strings.TrimRight(service, "/") + target.TargetPrefix + "/oauth/v3/token"
		headers.Set("X-Target-Service", a.audience)
	}
	form.Set("client_id", clientID)
	form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	form.Set("client_assertion", token.Value)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header = headers
	return req, nil
}
