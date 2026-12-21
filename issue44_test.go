package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// 两次同会话请求停在 HTTP 传输边界，直接比较发送的字节和凭据。
func TestConsecutiveModelRequestsKeepCredential(t *testing.T) {
	setRecoveryTestConfig(t, false, "official")
	useRecoveryAccount(t)
	accounts[0].Auth.Auth.RefreshToken = "synthetic-refresh"
	var firstBody []byte
	var firstHeader http.Header
	calls := 0
	cfg.HttpClient = &http.Client{Transport: retryTransportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.URL.String() != profileCN.chatURL() {
			t.Fatalf("unexpected call: %s %s", r.Method, r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Header.Values("Authorization")) != 1 || r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("X-Refresh-Token") != "" {
			t.Fatalf("incorrect authorization on call %d", calls)
		}
		if calls == 1 {
			firstBody, firstHeader = raw, r.Header.Clone()
		} else {
			if !bytes.Equal(firstBody, raw) {
				t.Fatal("outbound body changed")
			}
			for _, key := range []string{"Content-Encoding", "Content-Type", conversationIDHeader, "User-Agent", "X-Client-Platform"} {
				if firstHeader.Get(key) == "" || firstHeader.Get(key) != r.Header.Get(key) {
					t.Errorf("inconsistent %s", key)
				}
			}
			if r.Header.Get("acp-connection-id") != "" || firstHeader.Get("acp-connection-id") != "" {
				t.Errorf("CN CLI 2.191.3 must not send acp-connection-id")
			}
			for _, key := range []string{conversationRequestIDHeader, conversationMessageIDHeader, "X-Request-ID", "X-Root-Request-ID"} {
				if firstHeader.Get(key) == r.Header.Get(key) {
					t.Errorf("reused %s across two turns", key)
				}
			}
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(recoverySuccessSSE()))}, nil
	})}
	for range 2 {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"hy4flash-free","messages":[{"role":"user","content":"Reply only OK."}],"max_tokens":512,"stream":false}`))
		req.Header.Set("X-Session-ID", "test-session")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		newAPIHandler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status %d", rec.Code)
		}
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
}

func TestGatewayConversationSessionIsolation(t *testing.T) {
	id := func(session, key string) string {
		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		r.Header.Set("X-Session-ID", session)
		r.Header.Set("Authorization", "Bearer "+key)
		return prepareConversationContext(r, nil).ID
	}
	a := id("one", "a")
	if a == "" || a != id("one", "a") || a == id("two", "a") || a == id("one", "b") || id("", "a") == id("", "a") {
		t.Fatal("conversation ID must be scoped to a caller and conversation")
	}
}

func TestInvalidTokenModelRetry(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		refresh, retry, want, calls int
	}{
		{"recovered", 200, 200, 200, 2},
		{"still rejected", 200, 401, 401, 2},
		{"refresh unavailable", 503, 0, 401, 1},
		{"revoked", 401, 0, 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRecoveryTestConfig(t, false, "official")
			useRecoveryAccount(t)
			accounts[0] = newVerifiedTestAccount(t, "user-A")
			chats, refreshes := 0, 0
			var first http.Header
			cfg.HttpClient = &http.Client{Transport: retryTransportFunc(func(r *http.Request) (*http.Response, error) {
				status, data := 200, `{"code":0,"data":{"Packages":[]}}`
				h := make(http.Header)
				switch r.URL.Path {
				case "/v2/chat/completions":
					chats++
					if chats == 1 {
						first, status = r.Header.Clone(), 401
					} else {
						if r.Header.Get("Authorization") != "Bearer renewed" || r.Header.Get("acp-connection-id") != first.Get("acp-connection-id") ||
							r.Header.Get("X-Request-ID") != first.Get("X-Request-ID") {
							t.Fatal("wrong retry credential or session")
						}
						status, data = tc.retry, recoverySuccessSSE()
					}
					if status == 401 {
						h.Set("WWW-Authenticate", `Bearer realm="copilot", error="invalid_token"`)
						data = "<html>401</html>"
					}
				case "/v2/plugin/auth/token/refresh":
					refreshes++
					status, data = tc.refresh, `{"code":0,"data":{"accessToken":"renewed","expiresIn":3600}}`
					if status == 401 {
						data = `{"code":12153}`
					}
				case "/billing/meter/get-user-resource-summary":
				default:
					t.Fatal(r.URL.Path)
				}
				return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(data))}, nil
			})}
			w := serveRecoveryTest(t, "/v1/chat/completions", false, nil)
			if chats != tc.calls || refreshes != 1 || w.Code != tc.want || accounts[0].AuthInvalid != (tc.refresh == 401) {
				t.Fatalf("chat=%d refresh=%d status=%d invalid=%t", chats, refreshes, w.Code, accounts[0].AuthInvalid)
			}
		})
	}
}

func TestConcurrentInvalidTokenRefresh(t *testing.T) {
	setRecoveryTestConfig(t, false, "official")
	acc := newVerifiedTestAccount(t, "user-A")
	sent := acc.Auth
	var calls atomic.Int32
	cfg.HttpClient = &http.Client{Transport: retryTransportFunc(func(r *http.Request) (*http.Response, error) {
		data := `{"code":0,"data":{"Packages":[]}}`
		if r.URL.Path == "/v2/plugin/auth/token/refresh" {
			calls.Add(1)
			data = `{"code":0,"data":{"accessToken":"renewed","expiresIn":3600}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}
	results := make(chan bool, 8)
	for range cap(results) {
		go func() { results <- refreshRejectedAccess(context.Background(), acc, sent, 0, "test") }()
	}
	for range cap(results) {
		if !<-results {
			t.Error("renewal failed")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh count=%d", calls.Load())
	}
}

func TestRefreshDuringRelogin(t *testing.T) {
	for _, status := range []int{401, 200} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			setRecoveryTestConfig(t, false, "official")
			acc := newVerifiedTestAccount(t, "user-A")
			accounts = []*Account{acc}
			cfg.AuthDir, cfg.AuthExplicit, cfg.AuthFile = "", true, acc.Path
			login := *acc.Auth
			login.Auth.AccessToken = "new-login"
			cfg.HttpClient = &http.Client{Transport: retryTransportFunc(func(r *http.Request) (*http.Response, error) {
				code, data := 200, `{"code":0,"data":{"Packages":[]}}`
				if r.URL.Path == "/v2/plugin/auth/token/refresh" {
					if err := saveAuthTo(acc.Path, &login); err != nil {
						t.Fatal(err)
					}
					if err := ensureAccountLoaded(acc.Path, "new-login"); err != nil {
						t.Fatal(err)
					}
					if acc.Auth.Auth.AccessToken != "new-login" {
						t.Fatal("login not loaded")
					}
					code, data = status, `{"code":12153}`
					if status == 200 {
						data = `{"code":0,"data":{"accessToken":"old-session-refresh","expiresIn":3600}}`
					}
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(data))}, nil
			})}
			_ = refreshAccountToken(acc, "test", "old-refresh")
			disk, err := loadAccountFile(acc.Path)
			if err != nil || acc.Disabled || acc.Auth.Auth.AccessToken != "new-login" || disk.Auth.AccessToken != "new-login" || acc.RefreshFailCount != 0 {
				t.Fatalf("stale HTTP %d changed new login: disabled=%t failures=%d", status, acc.Disabled, acc.RefreshFailCount)
			}
		})
	}
}
