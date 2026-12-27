package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// intlCheckinAccount 构造国际站个人测试账号；测试服务器地址由 withIntlCheckinUpstream 临时接管
// profileINTL.Origin，不访问真实上游。
func intlCheckinAccount(uid string) *Account {
	return &Account{Path: "synthetic-intl-checkin.json", Auth: &StoredAuth{
		Edition: "intl",
		Auth:    StoredTokens{AccessToken: "synthetic-intl-checkin-token", Domain: "www.workbuddy.ai"},
		Account: StoredAccount{UID: uid},
	}}
}

func withIntlCheckinUpstream(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	oldOrigin, oldClient := profileINTL.Origin, cfg.HttpClient
	profileINTL.Origin, cfg.HttpClient = server.URL, server.Client()
	t.Cleanup(func() {
		profileINTL.Origin, cfg.HttpClient = oldOrigin, oldClient
		server.Close()
	})
	return server
}

func intlCheckinFixture(t *testing.T) (*dailyCheckinScheduler, *time.Time, checkinTarget) {
	t.Helper()
	chdirTemp(t)
	now := checkinAt(7, 0)
	s := newDailyCheckinScheduler(checkinStateFile)
	s.now = func() time.Time { return now }
	s.random = func(window time.Duration) (time.Duration, error) { return window / 2, nil }
	acc := intlCheckinAccount("synthetic-intl-checkin-user")
	accountMu.Lock()
	target := checkinTargetLocked(acc)
	oldAccounts := accounts
	accounts = []*Account{acc}
	accountMu.Unlock()
	oldStore := dailyCheckins
	dailyCheckins = s
	t.Cleanup(func() {
		dailyCheckins = oldStore
		accountMu.Lock()
		accounts = oldAccounts
		accountMu.Unlock()
	})
	return s, &now, target
}

func TestCheckinIntlPersonalEligibilityAndStateIsolation(t *testing.T) {
	cn := &Account{Path: "synthetic-cn-same-uid.json", Auth: &StoredAuth{
		Edition: "cn", Auth: StoredTokens{AccessToken: "synthetic-token"},
		Account: StoredAccount{UID: "shared-synthetic-uid"},
	}}
	intl := &Account{Path: "synthetic-intl-same-uid.json", Auth: &StoredAuth{
		Edition: "intl", Auth: StoredTokens{AccessToken: "synthetic-token"},
		Account: StoredAccount{UID: "shared-synthetic-uid"},
	}}
	intlEnterprise := &Account{Path: "synthetic-intl-enterprise.json", Auth: &StoredAuth{
		Edition: "intl", Auth: StoredTokens{AccessToken: "synthetic-token"},
		Account: StoredAccount{UID: "synthetic-intl-ent", EnterpriseID: "synthetic-ent"},
	}}
	intlDisabled := intlCheckinAccount("synthetic-intl-disabled")
	intlDisabled.Disabled = true

	accountMu.Lock()
	cnTarget := checkinTargetLocked(cn)
	intlTarget := checkinTargetLocked(intl)
	entTarget := checkinTargetLocked(intlEnterprise)
	disabledTarget := checkinTargetLocked(intlDisabled)
	accountMu.Unlock()

	if !cnTarget.supported || !cnTarget.eligible {
		t.Fatalf("cn personal account must stay supported: %+v", cnTarget)
	}
	if !intlTarget.supported || !intlTarget.eligible {
		t.Fatalf("intl personal account must be supported: %+v", intlTarget)
	}
	if cnTarget.key == intlTarget.key {
		t.Fatal("same UID on cn and intl must have distinct state keys")
	}
	if entTarget.supported || entTarget.eligible {
		t.Fatalf("intl enterprise account must stay excluded: %+v", entTarget)
	}
	if !disabledTarget.supported || disabledTarget.eligible {
		t.Fatalf("disabled intl account must be known but ineligible: %+v", disabledTarget)
	}
}

type recordedIntlCheckinRequest struct {
	method, path, body                                                                      string
	authorization, userID, domain, userAgent, origin, referer, contentType, accept          string
	traceID, ideType, ideName, ideVersion, clientID, requestedWith, product, clientPlatform string
}

func TestCheckinIntlProbeThenClaimContract(t *testing.T) {
	var mu sync.Mutex
	var requests []recordedIntlCheckinRequest
	server := withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1024))
		mu.Lock()
		requests = append(requests, recordedIntlCheckinRequest{
			method: r.Method, path: r.URL.Path, body: string(body),
			authorization: r.Header.Get("Authorization"), userID: r.Header.Get("X-User-Id"),
			domain: r.Header.Get("X-Domain"), userAgent: r.Header.Get("User-Agent"),
			origin: r.Header.Get("Origin"), referer: r.Header.Get("Referer"),
			contentType: r.Header.Get("Content-Type"), accept: r.Header.Get("Accept"),
			traceID: r.Header.Get("X-Trace-ID"), ideType: r.Header.Get("X-IDE-Type"),
			ideName: r.Header.Get("X-IDE-Name"), ideVersion: r.Header.Get("X-IDE-Version"),
			clientID: r.Header.Get("X-Client-ID"), requestedWith: r.Header.Get("X-Requested-With"),
			product: r.Header.Get("X-Product"), clientPlatform: r.Header.Get("X-Client-Platform"),
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/billing/meter/checkin-activity-status":
			_, _ = io.WriteString(w, `{"code":0,"msg":"OK","data":{"active":true,"today_checked_in":false}}`)
		case "/v2/billing/meter/daily-checkin":
			_, _ = io.WriteString(w, `{"code":0,"msg":"OK","data":{"credit":25,"credit_delayed":false}}`)
		default:
			t.Errorf("unexpected international check-in path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	acc := intlCheckinAccount("synthetic-intl-contract-uid")
	result, err := checkinAccountWithTrace(context.Background(), acc, "synthetic-intl-trace")
	if result != "ok" || err != nil {
		t.Fatalf("intl check-in result=%q err=%v", result, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("expected status probe then claim, got %d requests: %+v", len(requests), requests)
	}
	if requests[0].path != "/billing/meter/checkin-activity-status" || requests[1].path != "/v2/billing/meter/daily-checkin" {
		t.Fatalf("unexpected order/paths: %+v", requests)
	}
	for i, req := range requests {
		if req.method != http.MethodPost || req.body != "{}" {
			t.Fatalf("request %d must be POST with empty JSON object: %+v", i, req)
		}
		if req.authorization != "Bearer synthetic-intl-checkin-token" || req.userID != "synthetic-intl-contract-uid" {
			t.Fatalf("request %d missing auth identity: %+v", i, req)
		}
		if req.domain != "www.workbuddy.ai" {
			t.Fatalf("request %d domain header = %q", i, req.domain)
		}
		if req.userAgent != intlCheckinUserAgent || !strings.HasPrefix(req.userAgent, "Mozilla/5.0") {
			t.Fatalf("request %d user agent = %q", i, req.userAgent)
		}
		if req.origin != server.URL || req.referer != server.URL+"/" {
			t.Fatalf("request %d origin/referer = %q/%q", i, req.origin, req.referer)
		}
		if !strings.HasPrefix(req.contentType, "application/json") || !strings.Contains(req.accept, "application/json") {
			t.Fatalf("request %d content negotiation headers = %q/%q", i, req.contentType, req.accept)
		}
		if req.traceID != "" || req.ideType != "" || req.ideName != "" || req.ideVersion != "" ||
			req.clientID != "" || req.requestedWith != "" || req.product != "" || req.clientPlatform != "" {
			t.Fatalf("desktop/CLI fingerprint headers must not be sent: %+v", req)
		}
	}
}

func TestCheckinIntlActivityStatusDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
		wantCalls  int32
	}{
		{"active-unchecked-claims", `{"code":0,"data":{"active":true,"today_checked_in":false}}`, 200, "ok", 2},
		{"camelcase-checked", `{"code":0,"data":{"active":true,"todayCheckedIn":true}}`, 200, "already", 1},
		{"snake-case-checked", `{"code":0,"data":{"active":true,"today_checked_in":true}}`, 200, "already", 1},
		{"inactive", `{"code":0,"data":{"active":false,"today_checked_in":false}}`, 200, "inactive", 1},
		{"inactive-wins-over-checked", `{"code":0,"data":{"active":false,"today_checked_in":true}}`, 200, "inactive", 1},
		{"missing-active", `{"code":0,"data":{"today_checked_in":false}}`, 200, "failed", 1},
		{"missing-checked", `{"code":0,"data":{"active":true}}`, 200, "failed", 1},
		{"wrong-checked-type", `{"code":0,"data":{"active":true,"today_checked_in":"false"}}`, 200, "failed", 1},
		{"wrong-active-type", `{"code":0,"data":{"active":"true","today_checked_in":false}}`, 200, "failed", 1},
		{"null-data", `{"code":0,"data":null}`, 200, "failed", 1},
		{"missing-data", `{"code":0}`, 200, "failed", 1},
		{"business-closed", `{"code":41000,"msg":"活动未开始或已结束","data":{"active":true,"today_checked_in":false}}`, 200, "failed", 1},
		{"missing-code", `{"data":{"active":true,"today_checked_in":false}}`, 200, "failed", 1},
		{"http-500", `{"code":0,"data":{"active":true,"today_checked_in":false}}`, 500, "failed", 1},
		{"http-401", `{"code":40100,"msg":"登录状态失效"}`, 401, "failed", 1},
		{"http-403-restricted", `{"code":11140,"msg":"账号受限"}`, 403, "failed", 1},
		{"non-json", `<html>gateway error</html>`, 200, "failed", 1},
		{"empty-body", ``, 200, "failed", 1},
		{"redirect-not-followed", `{"code":0,"data":{"active":true,"today_checked_in":false}}`, 307, "failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 {
					if r.URL.Path != "/billing/meter/checkin-activity-status" || r.Method != http.MethodPost {
						t.Errorf("unexpected probe request %s %s", r.Method, r.URL.Path)
					}
					if tc.status == http.StatusTemporaryRedirect {
						w.Header().Set("Location", "/must-not-replay")
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				if r.URL.Path != "/v2/billing/meter/daily-checkin" {
					t.Errorf("unexpected follow-up request %s %s", r.Method, r.URL.Path)
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"credit":25}}`)
			})
			acc := intlCheckinAccount("synthetic-intl-status-uid")
			got, err := checkinAccountWithTrace(context.Background(), acc, "synthetic-intl-status-trace")
			if got != tc.want {
				t.Fatalf("result=%q want=%q err=%v", got, tc.want, err)
			}
			if (tc.want == "failed") != (err != nil) {
				t.Fatalf("result=%q err=%v inconsistent", got, err)
			}
			if tc.want == "inactive" && err != nil {
				t.Fatalf("inactive is a normal state, got err=%v", err)
			}
			if calls.Load() != tc.wantCalls {
				t.Fatalf("upstream calls=%d want=%d", calls.Load(), tc.wantCalls)
			}
		})
	}
}

func TestCheckinIntlClaimReceiptDecisions(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
		pending    bool
	}{
		{"success", `{"code":0,"data":{"credit":25}}`, 200, "ok", false},
		{"success-credit-delayed", `{"code":0,"data":{"credit":50,"credit_delayed":true}}`, 200, "ok", false},
		{"already-400-cn", `{"code":10001,"msg":"今天已签到，请明天再来"}`, 400, "already", false},
		{"already-409-cn", `{"code":10001,"msg":"今日已领取"}`, 409, "already", false},
		{"already-409-en", `{"code":409,"msg":"Already checked in today"}`, 409, "already", false},
		{"already-200-null", `null`, 200, "already", false},
		{"in-flight-429", `{"code":10001,"msg":"请求处理中，请勿重复操作"}`, 429, "failed", true},
		{"in-flight-exact-message", `{"code":10001,"msg":"请求处理中"}`, 429, "failed", true},
		{"429-other-message-not-in-flight", `{"code":10001,"msg":"今天已签到"}`, 429, "failed", false},
		{"400-unrelated", `{"code":400,"msg":"参数错误"}`, 400, "failed", false},
		{"missing-code", `{}`, 200, "failed", false},
		{"empty-body", ``, 200, "failed", false},
		{"non-json", `<html>gateway error</html>`, 200, "failed", false},
		{"cn-already-code-on-200-not-intl", `{"code":10001,"msg":"今天已签到"}`, 200, "failed", false},
		{"http-500-with-code0", `{"code":0}`, 500, "failed", false},
		{"auth-401", `{"code":40100,"msg":"登录状态失效"}`, 401, "failed", false},
		{"restricted-403", `{"code":11140,"msg":"账号受限"}`, 403, "failed", false},
		{"activity-ended-41000", `{"code":41000,"msg":"活动未开始或已结束"}`, 400, "failed", false},
		{"task-unavailable-40901", `{"code":40901,"msg":"任务暂不可领取"}`, 200, "failed", false},
		{"redirect-not-followed", `{"code":0}`, 307, "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 1 {
					if r.URL.Path != "/billing/meter/checkin-activity-status" {
						t.Errorf("unexpected probe path %s", r.URL.Path)
					}
					_, _ = io.WriteString(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
					return
				}
				if r.URL.Path != "/v2/billing/meter/daily-checkin" {
					t.Errorf("unexpected claim path %s", r.URL.Path)
				}
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "/must-not-replay")
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			acc := intlCheckinAccount("synthetic-intl-claim-uid")
			got, err := checkinAccountWithTrace(context.Background(), acc, "synthetic-intl-claim-trace")
			if got != tc.want {
				t.Fatalf("result=%q want=%q err=%v", got, tc.want, err)
			}
			if (tc.want == "failed") != (err != nil) {
				t.Fatalf("result=%q err=%v inconsistent", got, err)
			}
			if calls.Load() != 2 {
				t.Fatalf("expected exactly one probe and one claim, got %d calls", calls.Load())
			}
			var pending checkinPendingError
			if errors.As(err, &pending) != tc.pending {
				t.Fatalf("pending error=%t want=%t err=%v", errors.As(err, &pending), tc.pending, err)
			}
			if tc.pending && !strings.Contains(safeCheckinFailure(err), "处理同一笔领取") {
				t.Fatalf("pending failure message lost: %q", safeCheckinFailure(err))
			}
		})
	}
}

func TestCheckinIntlNetworkErrorMakesOneProbeOnly(t *testing.T) {
	var calls atomic.Int32
	withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("test server does not support hijacking")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	acc := intlCheckinAccount("synthetic-intl-network-uid")
	got, err := checkinAccountWithTrace(context.Background(), acc, "synthetic-intl-network-trace")
	if got != "failed" || err == nil || calls.Load() != 1 {
		t.Fatalf("network error must fail without internal retry: result=%q calls=%d err=%v", got, calls.Load(), err)
	}
	if strings.Contains(safeCheckinFailure(err), "synthetic-intl") {
		t.Fatal("network error details leaked into safe persisted message")
	}
}

func TestCheckinIntlDoesNotHoldModelLockDuringNetworkIO(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-release
		_, _ = io.WriteString(w, `{"code":0,"data":{"active":false,"today_checked_in":false}}`)
	})
	acc := intlCheckinAccount("synthetic-intl-lock-uid")
	done := make(chan struct{})
	go func() {
		_, _ = checkinAccount(context.Background(), acc)
		close(done)
	}()
	<-arrived
	available := acc.lock.TryRLock()
	if available {
		acc.lock.RUnlock()
	}
	close(release)
	<-done
	if !available {
		t.Fatal("intl check-in network IO blocked model credential reads")
	}
}

func TestCheckinIntlSchedulerTwoStepSuccessPersistsAndStaysSigned(t *testing.T) {
	s, now, target := intlCheckinFixture(t)
	targets := []checkinTarget{target}
	var statusCalls, claimCalls atomic.Int32
	withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/checkin-activity-status":
			statusCalls.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		case "/v2/billing/meter/daily-checkin":
			claimCalls.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"credit":25,"credit_delayed":true}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})

	if jobs := s.planAndClaim(*now, targets, true); len(jobs) != 0 {
		t.Fatal("startup before window must not dispatch intl check-in")
	}
	*now = checkinAt(8, 45)
	jobs := s.planAndClaim(*now, targets, false)
	if len(jobs) != 1 || jobs[0].attempt != 1 {
		t.Fatalf("intl first scheduled attempt missing: %+v", jobs)
	}
	s.runJob(context.Background(), jobs[0])
	view := s.view(target, *now)
	if view.Status != "success" || view.Attempts != 1 || checkinDisplay(view, "intl", *now) != "已签" {
		t.Fatalf("intl success view wrong: %+v display=%q", view, checkinDisplay(view, "intl", *now))
	}
	if statusCalls.Load() != 1 || claimCalls.Load() != 1 {
		t.Fatalf("expected one probe and one claim: status=%d claim=%d", statusCalls.Load(), claimCalls.Load())
	}
	if len(s.planAndClaim(checkinAt(9, 45), targets, false)) != 0 {
		t.Fatal("intl success retried in retry window")
	}
	restarted := newDailyCheckinScheduler(s.file)
	restarted.now = s.now
	if restarted.view(target, *now).Status != "success" || len(restarted.planAndClaim(*now, targets, true)) != 0 {
		t.Fatal("intl success not retained across restart")
	}
	if statusCalls.Load() != 1 || claimCalls.Load() != 1 {
		t.Fatal("restart re-sent intl check-in")
	}
	raw, _ := os.ReadFile(s.file)
	for _, private := range []string{"synthetic-intl-checkin-token", "synthetic-intl-checkin-user", "synthetic-intl-checkin.json"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("intl state leaked private identity: %s", private)
		}
	}
}

func TestCheckinIntlFailureRetriesOnceWithFreshProbe(t *testing.T) {
	s, now, target := intlCheckinFixture(t)
	targets := []checkinTarget{target}
	var statusCalls, claimCalls atomic.Int32
	withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/checkin-activity-status":
			statusCalls.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		case "/v2/billing/meter/daily-checkin":
			if claimCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"code":500,"msg":"synthetic temporary failure"}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"credit":25}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})

	s.planAndClaim(*now, targets, true)
	*now = checkinAt(8, 45)
	s.runJob(context.Background(), s.planAndClaim(*now, targets, false)[0])
	view := s.view(target, *now)
	if view.Status != "failed" || view.Attempts != 1 || view.NextAt != checkinAt(9, 45).Unix() {
		t.Fatalf("intl first failure state wrong: %+v", view)
	}
	if statusCalls.Load() != 1 || claimCalls.Load() != 1 {
		t.Fatalf("first attempt calls wrong: status=%d claim=%d", statusCalls.Load(), claimCalls.Load())
	}
	for _, at := range []time.Time{checkinAt(9, 0), checkinAt(9, 30), checkinAt(9, 44)} {
		if len(s.planAndClaim(at, targets, false)) != 0 {
			t.Fatal("intl retry fired before the random retry slot")
		}
	}
	*now = checkinAt(9, 45)
	second := s.planAndClaim(*now, targets, false)
	if len(second) != 1 || second[0].attempt != 2 {
		t.Fatalf("intl exactly one retry missing: %+v", second)
	}
	s.runJob(context.Background(), second[0])
	if view := s.view(target, *now); view.Status != "success" || view.Attempts != 2 {
		t.Fatalf("intl retry success state wrong: %+v", view)
	}
	if statusCalls.Load() != 2 || claimCalls.Load() != 2 {
		t.Fatalf("retry must probe again then claim once: status=%d claim=%d", statusCalls.Load(), claimCalls.Load())
	}
	for _, at := range []time.Time{checkinAt(9, 59), checkinAt(10, 0), checkinAt(23, 59)} {
		if len(s.planAndClaim(at, targets, false)) != 0 {
			t.Fatal("intl third attempt appeared")
		}
	}
	if statusCalls.Load() != 2 || claimCalls.Load() != 2 {
		t.Fatal("extra intl upstream calls after success")
	}
}

func TestCheckinIntlInFlightRetryRechecksWithoutDuplicateClaim(t *testing.T) {
	s, now, target := intlCheckinFixture(t)
	targets := []checkinTarget{target}
	var statusCalls, claimCalls atomic.Int32
	withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/billing/meter/checkin-activity-status":
			if statusCalls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"active":true,"today_checked_in":true}}`)
		case "/v2/billing/meter/daily-checkin":
			claimCalls.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"code":10001,"msg":"请求处理中，请勿重复操作"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})

	s.planAndClaim(*now, targets, true)
	*now = checkinAt(8, 45)
	s.runJob(context.Background(), s.planAndClaim(*now, targets, false)[0])
	view := s.view(target, *now)
	if view.Status != "failed" || view.Attempts != 1 || !strings.Contains(view.Message, "处理同一笔领取") {
		t.Fatalf("in-flight receipt must be recorded without claiming success: %+v", view)
	}
	if view.NextAt != checkinAt(9, 45).Unix() || statusCalls.Load() != 1 || claimCalls.Load() != 1 {
		t.Fatalf("in-flight first attempt wrong: view=%+v status=%d claim=%d", view, statusCalls.Load(), claimCalls.Load())
	}
	*now = checkinAt(9, 45)
	second := s.planAndClaim(*now, targets, false)
	if len(second) != 1 || second[0].attempt != 2 {
		t.Fatalf("in-flight retry slot missing: %+v", second)
	}
	s.runJob(context.Background(), second[0])
	if view := s.view(target, *now); view.Status != "success" || view.Attempts != 2 {
		t.Fatalf("in-flight retry should resolve as already signed: %+v", view)
	}
	if statusCalls.Load() != 2 || claimCalls.Load() != 1 {
		t.Fatalf("retry must re-probe and not duplicate claim: status=%d claim=%d", statusCalls.Load(), claimCalls.Load())
	}
}

func TestCheckinIntlInactiveMarksMissedWithoutClaimOrRetry(t *testing.T) {
	s, now, target := intlCheckinFixture(t)
	targets := []checkinTarget{target}
	var calls atomic.Int32
	withIntlCheckinUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/billing/meter/checkin-activity-status" {
			t.Errorf("inactive activity must not send claim, got %s", r.URL.Path)
		}
		calls.Add(1)
		_, _ = io.WriteString(w, `{"code":0,"data":{"active":false,"today_checked_in":false}}`)
	})

	s.planAndClaim(*now, targets, true)
	*now = checkinAt(8, 45)
	s.runJob(context.Background(), s.planAndClaim(*now, targets, false)[0])
	view := s.view(target, *now)
	if view.Status != "missed" || view.Attempts != 1 || !strings.Contains(view.Message, "活动未开启") {
		t.Fatalf("inactive activity should be recorded as missed with fixed message: %+v", view)
	}
	if got := checkinDisplay(view, "intl", *now); got != "未签" {
		t.Fatalf("inactive display = %q want 未签", got)
	}
	if view.NextAt != 0 || len(s.planAndClaim(checkinAt(9, 45), targets, false)) != 0 {
		t.Fatal("inactive activity must not enter failure retry")
	}
	restarted := newDailyCheckinScheduler(s.file)
	restarted.now = s.now
	if len(restarted.planAndClaim(checkinAt(9, 59), targets, true)) != 0 || calls.Load() != 1 {
		t.Fatal("inactive state must survive restart without another probe")
	}
}

func TestCheckinMixedPoolSchedulesPersonalCNAndIntlOnly(t *testing.T) {
	chdirTemp(t)
	now := checkinAt(7, 0)
	s := newDailyCheckinScheduler(checkinStateFile)
	s.now = func() time.Time { return now }
	s.random = func(window time.Duration) (time.Duration, error) { return window / 2, nil }
	cn := &Account{Path: "synthetic-cn-mixed.json", Auth: &StoredAuth{
		Edition: "cn", Auth: StoredTokens{AccessToken: "synthetic-token"},
		Account: StoredAccount{UID: "shared-synthetic-uid"},
	}}
	intl := intlCheckinAccount("shared-synthetic-uid")
	intlEnterprise := &Account{Path: "synthetic-intl-mixed-enterprise.json", Auth: &StoredAuth{
		Edition: "intl", Auth: StoredTokens{AccessToken: "synthetic-token"},
		Account: StoredAccount{UID: "synthetic-ent-uid", EnterpriseID: "synthetic-ent"},
	}}
	accountMu.Lock()
	targets := []checkinTarget{checkinTargetLocked(cn), checkinTargetLocked(intl), checkinTargetLocked(intlEnterprise)}
	accountMu.Unlock()

	if jobs := s.planAndClaim(now, targets, true); len(jobs) != 0 {
		t.Fatal("mixed pool dispatched before 08:00")
	}
	if len(s.doc.Plans) != 2 {
		t.Fatalf("expected exactly cn and intl personal plans, got %d: %+v", len(s.doc.Plans), s.doc.Plans)
	}
	if s.doc.Plans[targets[0].key] == nil || s.doc.Plans[targets[1].key] == nil || s.doc.Plans[targets[2].key] != nil {
		t.Fatal("mixed pool plan membership wrong")
	}
	now = checkinAt(8, 45)
	jobs := s.planAndClaim(now, targets, false)
	if len(jobs) != 2 {
		t.Fatalf("both personal accounts should dispatch at their due time, got %d", len(jobs))
	}
	for _, job := range jobs {
		if job.attempt != 1 || job.date != "2026-10-25" {
			t.Fatalf("mixed pool job wrong: %+v", job)
		}
	}
}

// 国际站个人账号与国内站个人账号必须生成完全相同的北京时间计划：
// 首次随机窗口 08:00–09:30、失败重试窗口 09:30–10:00，均与服务器/海外时区无关。
func TestCheckinIntlUsesSameBeijingWindowsAsCN(t *testing.T) {
	chdirTemp(t)
	now := checkinAt(7, 0)
	s := newDailyCheckinScheduler(checkinStateFile)
	s.now = func() time.Time { return now }
	s.random = func(window time.Duration) (time.Duration, error) { return window / 2, nil }
	cn := &Account{Path: "synthetic-cn-beijing-window.json", Auth: &StoredAuth{
		Edition: "cn", Auth: StoredTokens{AccessToken: "synthetic-token"},
		Account: StoredAccount{UID: "synthetic-cn-beijing-window-uid"},
	}}
	intl := intlCheckinAccount("synthetic-intl-beijing-window-uid")
	accountMu.Lock()
	cnTarget, intlTarget := checkinTargetLocked(cn), checkinTargetLocked(intl)
	accountMu.Unlock()

	if jobs := s.planAndClaim(now, []checkinTarget{cnTarget, intlTarget}, true); len(jobs) != 0 {
		t.Fatal("07:00 Beijing must not dispatch either site")
	}
	wantFirst := checkinAt(8, 45).UnixMilli()
	wantRetry := checkinAt(9, 45).UnixMilli()
	for name, target := range map[string]checkinTarget{"cn": cnTarget, "intl": intlTarget} {
		p := s.doc.Plans[target.key]
		if p == nil {
			t.Fatalf("%s account plan missing", name)
		}
		if p.FirstAt != wantFirst || p.RetryAt != wantRetry {
			t.Fatalf("%s windows = %d/%d, want %d/%d", name, p.FirstAt, p.RetryAt, wantFirst, wantRetry)
		}
	}
	// 08:45 北京时间是两边共同的首签时刻。
	now = checkinAt(8, 45)
	jobs := s.planAndClaim(now, []checkinTarget{cnTarget, intlTarget}, false)
	if len(jobs) != 2 {
		t.Fatalf("both sites should dispatch at 08:45 Beijing, got %d", len(jobs))
	}
	for _, job := range jobs {
		if job.date != "2026-10-25" || job.attempt != 1 {
			t.Fatalf("unexpected job window: %+v", job)
		}
	}
}

// 国际站账号不能按 UTC 或其他海外时区判断签到日与窗口：
// UTC 23:59 已是北京时间次日 07:59，仍须等待到北京时间 08:00 才允许启动补签。
func TestCheckinIntlBeijingDayRollIndependentOfServerZone(t *testing.T) {
	s, now, target := intlCheckinFixture(t)
	targets := []checkinTarget{target}

	beijingNextDay0759 := time.Date(2026, 10, 25, 23, 59, 0, 0, time.UTC) // 北京时间 2026-10-26 07:59
	for name, at := range map[string]time.Time{
		"UTC":     beijingNextDay0759,
		"UTC-8":   beijingNextDay0759.In(time.FixedZone("UTC-8", -8*3600)),
		"UTC+12":  beijingNextDay0759.In(time.FixedZone("UTC+12", 12*3600)),
		"服务器本地时区": checkinAt(7, 59).AddDate(0, 0, 1),
	} {
		if got := checkinDay(at); got != "2026-10-26" {
			t.Fatalf("%s representation gave Beijing day %q", name, got)
		}
		start, retry, end := checkinWindows(at)
		if !start.Equal(time.Date(2026, 10, 26, 8, 0, 0, 0, checkinZone)) ||
			!retry.Equal(time.Date(2026, 10, 26, 9, 30, 0, 0, checkinZone)) ||
			!end.Equal(time.Date(2026, 10, 26, 10, 0, 0, 0, checkinZone)) {
			t.Fatalf("%s windows not Beijing 08:00/09:30/10:00: %s %s %s", name, start, retry, end)
		}
	}

	// 虽然 UTC 日期仍是 10 月 25 日且已过 23:59，但北京时间是次日 07:59，不能提前签到。
	*now = beijingNextDay0759
	if jobs := s.planAndClaim(*now, targets, true); len(jobs) != 0 {
		t.Fatalf("intl account dispatched at Beijing 07:59 based on a non-Beijing clock: %+v", jobs)
	}
	if s.doc.Date != "2026-10-26" {
		t.Fatalf("intl plan date = %q, want Beijing 2026-10-26", s.doc.Date)
	}
	if p := s.doc.Plans[target.key]; p == nil || p.FirstAt != time.Date(2026, 10, 26, 8, 45, 0, 0, checkinZone).UnixMilli() ||
		p.RetryAt != time.Date(2026, 10, 26, 9, 45, 0, 0, checkinZone).UnixMilli() {
		t.Fatalf("intl plan was not placed in Beijing windows: %+v", p)
	}

	// UTC 00:00 == 北京时间 08:00，此刻起才允许启动补签。
	*now = time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)
	jobs := s.planAndClaim(*now, targets, true)
	if len(jobs) != 1 || jobs[0].attempt != 1 || jobs[0].date != "2026-10-26" {
		t.Fatalf("intl startup at Beijing 08:00 wrong: %+v", jobs)
	}
}
