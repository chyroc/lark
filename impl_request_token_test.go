package lark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

type assertionProviderFunc func(context.Context, string) (*larkcore.Token, error)

func (f assertionProviderFunc) RetrieveToken(ctx context.Context, audience string) (*larkcore.Token, error) {
	return f(ctx, audience)
}

type assertionHTTPClientFunc func(context.Context, *http.Request) (*http.Response, error)

func (f assertionHTTPClientFunc) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return f(ctx, req)
}

func assertionResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func tenantHeader(ctx context.Context, client *Lark) (string, error) {
	req := &rawHttpRequest{Headers: make(map[string]string)}
	err := req.parseHeader(ctx, client, &RawRequestReq{NeedTenantAccessToken: true, MethodOption: newMethodOption(nil)})
	return req.Headers[httpRequestHeaderAuthorization], err
}

func TestClientAssertionDirectAndProxy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target *larkcore.TargetInfo
		url    string
	}{
		{name: "direct", url: "https://aud.example/oauth/v3/token"},
		{name: "proxy", target: &larkcore.TargetInfo{TargetService: "https://proxy.example", TargetPrefix: "/gateway"}, url: "https://proxy.example/gateway/oauth/v3/token"},
		{name: "proxy without scheme", target: &larkcore.TargetInfo{TargetService: "proxy.example", TargetPrefix: "/proxy"}, url: "https://proxy.example/proxy/oauth/v3/token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := assertionProviderFunc(func(_ context.Context, audience string) (*larkcore.Token, error) {
				if audience != "aud.example" {
					return nil, fmt.Errorf("unexpected audience: %s", audience)
				}
				return &larkcore.Token{Value: "test-assertion", TargetInfo: tc.target}, nil
			})
			httpClient := assertionHTTPClientFunc(func(_ context.Context, req *http.Request) (*http.Response, error) {
				if req.URL.String() != tc.url || req.Method != http.MethodPost {
					return nil, fmt.Errorf("unexpected token endpoint: %s %s", req.Method, req.URL)
				}
				if req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					return nil, errors.New("unexpected content type")
				}
				if err := req.ParseForm(); err != nil {
					return nil, err
				}
				for key, want := range map[string]string{
					"client_id": "configured-app", "grant_type": "client_credentials",
					"client_assertion": "test-assertion", "client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer",
				} {
					if req.Form.Get(key) != want {
						return nil, fmt.Errorf("unexpected %s", key)
					}
				}
				if tc.target != nil && req.Header.Get("X-Target-Service") != "aud.example" {
					return nil, errors.New("missing target audience")
				}
				if tc.target == nil && req.Header.Get("X-Target-Service") != "" {
					return nil, errors.New("unexpected proxy header on direct request")
				}
				return assertionResponse(http.StatusOK, `{"access_token":"tenant-token","expires_in":3600}`), nil
			})
			client := New(WithAppCredential("configured-app", "unused-secret"), WithClientAssertionProvider(provider, "aud.example"), WithHttpClient(httpClient))
			header, err := tenantHeader(context.Background(), client)
			if err != nil || header != "Bearer tenant-token" {
				t.Fatalf("header=%q, err=%v", header, err)
			}
		})
	}
}

func TestClientAssertionCacheAndIsolation(t *testing.T) {
	var providerCalls, httpCalls int32
	sharedStore := NewStoreMemory()
	provider := assertionProviderFunc(func(_ context.Context, audience string) (*larkcore.Token, error) {
		atomic.AddInt32(&providerCalls, 1)
		return &larkcore.Token{Value: audience}, nil
	})
	httpClient := assertionHTTPClientFunc(func(_ context.Context, req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&httpCalls, 1)
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		return assertionResponse(http.StatusOK, fmt.Sprintf(`{"access_token":%q,"expires_in":3600}`, "tenant-"+req.Form.Get("client_assertion"))), nil
	})
	clients := []*Lark{
		New(WithAppCredential("same-app", ""), WithClientAssertionProvider(provider, "a.example"), WithHttpClient(httpClient), WithStore(sharedStore)),
		New(WithAppCredential("same-app", ""), WithClientAssertionProvider(provider, "b.example"), WithHttpClient(httpClient), WithStore(sharedStore)),
	}
	var wg sync.WaitGroup
	errorsCh := make(chan error, 24)
	for i, client := range clients {
		for j := 0; j < 12; j++ {
			wg.Add(1)
			go func(client *Lark, audience string) {
				defer wg.Done()
				header, err := tenantHeader(context.Background(), client)
				if err != nil || header != "Bearer tenant-"+audience {
					errorsCh <- fmt.Errorf("header=%q, err=%v", header, err)
				}
			}(client, []string{"a.example", "b.example"}[i])
		}
	}
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		t.Error(err)
	}
	header, err := tenantHeader(context.Background(), clients[0].clone("tenant-key"))
	if err != nil || header != "Bearer tenant-a.example" {
		t.Fatalf("clone header=%q, err=%v", header, err)
	}
	if providerCalls != 2 || httpCalls != 2 {
		t.Fatalf("provider calls=%d, HTTP calls=%d; want 2 each", providerCalls, httpCalls)
	}
}

func TestClientAssertionRetriesAndRefresh(t *testing.T) {
	sentinel := errors.New("temporary provider failure")
	var providerCalls, httpCalls int
	provider := assertionProviderFunc(func(context.Context, string) (*larkcore.Token, error) {
		providerCalls++
		if providerCalls == 1 {
			return nil, sentinel
		}
		return &larkcore.Token{Value: "assertion"}, nil
	})
	httpClient := assertionHTTPClientFunc(func(context.Context, *http.Request) (*http.Response, error) {
		httpCalls++
		if httpCalls == 1 {
			return assertionResponse(http.StatusBadRequest, `{"error":"invalid_grant"}`), nil
		}
		return assertionResponse(http.StatusOK, `{"access_token":"short-lived","expires_in":1}`), nil
	})
	client := New(WithAppCredential("app", ""), WithClientAssertionProvider(provider, "aud.example"), WithHttpClient(httpClient))
	if _, err := tenantHeader(context.Background(), client); !errors.Is(err, sentinel) {
		t.Fatalf("provider failure was not preserved: %v", err)
	}
	if _, err := tenantHeader(context.Background(), client); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("token API failure was not returned: %v", err)
	}
	for i := 0; i < 2; i++ {
		if header, err := tenantHeader(context.Background(), client); err != nil || header != "Bearer short-lived" {
			t.Fatalf("header=%q, err=%v", header, err)
		}
	}
	if providerCalls != 4 || httpCalls != 3 {
		t.Fatalf("provider calls=%d, HTTP calls=%d; failed and near-expiry results must be retried", providerCalls, httpCalls)
	}
}

func TestClientAssertionValidation(t *testing.T) {
	validProvider := assertionProviderFunc(func(context.Context, string) (*larkcore.Token, error) {
		return &larkcore.Token{Value: "assertion"}, nil
	})
	for _, tc := range []struct {
		name, appID, audience, want string
		provider                    ClientAssertionProvider
		isISV                       bool
	}{
		{name: "invalid audience", appID: "app", audience: "https://aud.example", provider: validProvider, want: "audience must be"},
		{name: "nil provider", appID: "app", audience: "aud.example", want: "provider must not be nil"},
		{name: "missing app", audience: "aud.example", provider: validProvider, want: "application ID"},
		{name: "marketplace", appID: "app", audience: "aud.example", provider: validProvider, isISV: true, want: "self-built apps"},
		{name: "nil assertion", appID: "app", audience: "aud.example", provider: assertionProviderFunc(func(context.Context, string) (*larkcore.Token, error) { return nil, nil }), want: "empty client assertion"},
		{name: "empty assertion", appID: "app", audience: "aud.example", provider: assertionProviderFunc(func(context.Context, string) (*larkcore.Token, error) { return &larkcore.Token{}, nil }), want: "empty client assertion"},
		{name: "invalid proxy", appID: "app", audience: "aud.example", provider: assertionProviderFunc(func(context.Context, string) (*larkcore.Token, error) {
			return &larkcore.Token{Value: "assertion", TargetInfo: &larkcore.TargetInfo{}}, nil
		}), want: "without TargetService"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := New(WithAppCredential(tc.appID, ""), WithClientAssertionProvider(tc.provider, tc.audience), WithISV(tc.isISV), WithHttpClient(assertionHTTPClientFunc(func(context.Context, *http.Request) (*http.Response, error) {
				t.Error("validation failure must not send an HTTP request")
				return nil, errors.New("unexpected HTTP request")
			})))
			if _, err := tenantHeader(context.Background(), client); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v; want %q", err, tc.want)
			}
		})
	}
}

func TestClientAssertionPreservesOtherAuth(t *testing.T) {
	client := New()
	client.mock.MockGetTenantAccessToken(func(context.Context) (*TokenExpire, *Response, error) {
		return &TokenExpire{Token: "original-token"}, &Response{}, nil
	})
	if header, err := tenantHeader(context.Background(), client); err != nil || header != "Bearer original-token" {
		t.Fatalf("original authentication: header=%q, err=%v", header, err)
	}
	invalidClient := New(WithClientAssertionProvider(nil, "aud.example"))
	req := &rawHttpRequest{Headers: make(map[string]string)}
	err := req.parseHeader(context.Background(), invalidClient, &RawRequestReq{
		NeedUserAccessToken: true, NeedTenantAccessToken: true,
		MethodOption: newMethodOption([]MethodOptionFunc{WithUserAccessToken("user-token")}),
	})
	if err != nil || req.Headers[httpRequestHeaderAuthorization] != "Bearer user-token" {
		t.Fatalf("user authentication: header=%q, err=%v", req.Headers[httpRequestHeaderAuthorization], err)
	}
	invalidClient.mock.MockGetAppAccessToken(func(context.Context) (*TokenExpire, *Response, error) {
		return &TokenExpire{Token: "app-token"}, &Response{}, nil
	})
	err = req.parseHeader(context.Background(), invalidClient, &RawRequestReq{NeedAppAccessToken: true, MethodOption: newMethodOption(nil)})
	if err != nil || req.Headers[httpRequestHeaderAuthorization] != "Bearer app-token" {
		t.Fatalf("app authentication: header=%q, err=%v", req.Headers[httpRequestHeaderAuthorization], err)
	}
}
