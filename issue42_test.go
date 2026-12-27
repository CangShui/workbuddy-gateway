package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestModelUpstreamAuthRejectionDoesNotDestroyCredentials(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		second     bool
		wantStatus int
		invalid    bool
	}{
		{"HTML401可换号", 401, "<html>Authorization Required</html>", true, 200, false},
		{"空403无其他账号", 403, "", false, 403, false},
		{"普通JSON403可换号", 403, `{"msg":"permission denied"}`, true, 200, false},
		{"确认登录失效保留凭据", 401, `{"code":12153}`, true, 200, true},
		{"内容审核不换号", 403, `{"code":11140,"msg":"content failed safety review"}`, true, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRecoveryTestConfig(t, true, "official")
			useRecoveryAccount(t)
			first := accounts[0]
			first.Path = "workbuddy-first.json"
			const stored = `{"auth":{"accessToken":"synthetic"}}`
			if err := os.WriteFile(first.Path, []byte(stored), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.second {
				accounts = append(accounts, &Account{Path: "workbuddy-second.json", Auth: &StoredAuth{
					Edition: "cn", Auth: StoredTokens{AccessToken: "other-synthetic", ExpiresAt: time.Now().Add(time.Hour).Unix()},
				}})
			}
			rrIndex = 0
			calls := 0
			cfg.HttpClient = &http.Client{Transport: retryTransportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				status, data := tc.status, tc.body
				if req.Header.Get("Authorization") == "Bearer other-synthetic" {
					status, data = http.StatusOK, recoverySuccessSSE()
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(data))}, nil
			})}
			w := serveRecoveryTest(t, "/v1/chat/completions", false, nil)
			wantCalls := 1
			if tc.wantStatus == 200 {
				wantCalls = 2
			}
			if w.Code != tc.wantStatus || calls != wantCalls {
				t.Fatalf("HTTP=%d calls=%d response=%s", w.Code, calls, w.Body.String())
			}
			if first.Disabled != tc.invalid || first.AuthInvalid != tc.invalid || !first.CooldownUntil.IsZero() {
				t.Fatalf("调度状态：disabled=%t authInvalid=%t cooldown=%s", first.Disabled, first.AuthInvalid, first.CooldownUntil)
			}
			disk, err := os.ReadFile(first.Path)
			if err != nil || string(disk) != stored {
				t.Fatal("不得删除或改写凭据")
			}
			marker, err := os.ReadFile(markerPath(first.Path))
			if tc.invalid {
				var state disabledMarker
				if err != nil || json.Unmarshal(marker, &state) != nil || !state.AuthInvalid {
					t.Fatal("明确失效应持久化为登录失效")
				}
			} else if !os.IsNotExist(err) || strings.Contains(w.Body.String(), "请重新登录") {
				t.Fatal("未确认失效不应写入标记或提示重新登录")
			}
		})
	}
}

func TestWebSearchUnconfirmed401LeavesAccountSchedulable(t *testing.T) {
	acc := webSearchTestAccount()
	withWebSearchUpstream(t, acc, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "<html>Authorization Required</html>")
	}))
	if err := os.WriteFile(acc.Path, []byte("synthetic credential"), 0600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"test"}`))
	rec := httptest.NewRecorder()
	handleWebSearch(rec, req)
	if rec.Code != 401 || !strings.Contains(rec.Body.String(), "未确认登录失效") || strings.Contains(rec.Body.String(), "请重新登录") {
		t.Fatalf("HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	if acc.Disabled || acc.AuthInvalid || !acc.CooldownUntil.IsZero() {
		t.Fatal("临时拒绝不应改变搜索账号的调度状态")
	}
	if _, err := os.Stat(acc.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(markerPath(acc.Path)); !os.IsNotExist(err) {
		t.Fatal("临时拒绝不应写入失效标记")
	}
}

func TestWebAccountDeleteMatchesSelectedPath(t *testing.T) {
	isolateAdminFeatures(t)
	if err := os.Mkdir("second", 0700); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(t.TempDir(), "workbuddy-repeat.json")
	second := filepath.Join("second", filepath.Base(first))
	for _, p := range []string{first, second} {
		if err := os.WriteFile(p, []byte(`{"auth":{"accessToken":"synthetic"}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg.AuthExplicit, cfg.AuthFile, cfg.AuthDir = true, first+","+second, ""
	if err := loadAccounts(); err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(handleWebUIAccountDelete)
	deleteFile := func(path string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"file": path})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/api/account-delete", bytes.NewReader(raw)))
		return w
	}
	for _, path := range []string{filepath.Base(first), filepath.Join("unknown", filepath.Base(first))} {
		if w := deleteFile(path); w.Code != 400 {
			t.Fatalf("不明确的目标应拒绝：HTTP=%d body=%s", w.Code, w.Body.String())
		}
	}
	if w := deleteFile(first); w.Code != 200 {
		t.Fatalf("账号行的绝对路径应可删除：HTTP=%d body=%s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatal("未移除选中的凭据")
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("不应删除同名的其他凭据：%v", err)
	}
	if len(accounts) != 1 || accounts[0].Path != second {
		t.Fatal("账号池应只保留未选中的账号")
	}
	if w := deleteFile(second); w.Code != 200 {
		t.Fatalf("账号池中带目录的相对路径应可删除：HTTP=%d body=%s", w.Code, w.Body.String())
	}
}

func TestWebLoginAutoDiscoveryDoesNotLoadDuplicatePath(t *testing.T) {
	isolateAdminFeatures(t)
	cfg.AuthExplicit, cfg.AuthDir = false, ""
	path, err := filepath.Abs("workbuddy-added.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"auth":{"accessToken":"synthetic"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureAccountLoaded(path, "login-test"); err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Path != filepath.Base(path) {
		t.Fatalf("网页新增与自动发现应使用同一个账号条目：%+v", accounts)
	}
}

func TestAutoDiscoveryAppliesExistingAbsoluteLoginMarker(t *testing.T) {
	isolateAdminFeatures(t)
	cfg.AuthExplicit, cfg.AuthDir = false, ""
	const name = "workbuddy-marked.json"
	path, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"auth":{"accessToken":"synthetic"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	older := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, older, older); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(disabledMarker{Path: path, AuthInvalid: true, Reason: "登录失效"})
	if err := os.WriteFile(markerPath(path), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadAccounts(); err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Path != name || !accounts[0].AuthInvalid || !accounts[0].Disabled {
		t.Fatalf("应将旧版绝对路径标记应用到自动发现的同一个账号：%+v", accounts)
	}
}

func TestCredentialReloadDeduplicatesLogsWithoutDelayingRecovery(t *testing.T) {
	isolateAdminFeatures(t)
	accountMu.Lock()
	previousFailures := reloadParseFailures
	reloadParseFailures = nil
	accountMu.Unlock()
	t.Cleanup(func() {
		accountMu.Lock()
		reloadParseFailures = previousFailures
		accountMu.Unlock()
	})
	cfg.AuthExplicit, cfg.AuthDir = false, ""
	const path = "workbuddy-bad.json"
	var audit bytes.Buffer
	old := log.Writer()
	log.SetOutput(&audit)
	t.Cleanup(func() { log.SetOutput(old) })
	for i, raw := range []string{`{}`, `{}`, `{`, `{"auth":{"accessToken":"synthetic"}}`, `{}`, `{}`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		updated, err := reloadAccountsResult("reload-test")
		if i == 3 {
			if err != nil || !updated || len(accounts) != 1 {
				t.Fatalf("文件修好后应在紧接的一轮加载：changed=%t error=%v", updated, err)
			}
		} else if err == nil || updated {
			t.Fatalf("第 %d 轮仍应报告坏文件：changed=%t error=%v", i, updated, err)
		}
	}
	if n := strings.Count(audit.String(), "阶段=解析 结果=失败"); n != 3 {
		t.Fatalf("首次失败、原因变化和恢复后再失败应各记一次，实际 %d 条：%s", n, audit.String())
	}
	if len(accounts) != 1 || accounts[0].Auth.Auth.AccessToken != "synthetic" {
		t.Fatal("已加载凭据暂不可解析时应保留旧凭据")
	}
}
