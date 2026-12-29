package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResolveCredentialPathRejectsEscapes(t *testing.T) {
	chdirTemp(t)
	path, err := resolveCredentialPath("workbuddy4.json")
	if err != nil {
		t.Fatalf("合法文件名被拒绝: %v", err)
	}
	if filepath.Base(path) != "workbuddy4.json" || !filepath.IsAbs(path) {
		t.Fatalf("应解析成运行目录下的绝对路径: %s", path)
	}
	for _, bad := range []string{"", "  ", "other.json", "WB000.json", "WB1000.json", "WB3.json", "WB+01.json", "../WB003.json", "../workbuddy1.json", "sub/workbuddy1.json",
		`sub\workbuddy1.json`, "workbuddy1.json/../workbuddy2.json", "workbuddy*.json"} {
		if _, err := resolveCredentialPath(bad); err == nil {
			t.Fatalf("应拒绝越界或非法的凭据名: %q", bad)
		}
	}
}

func TestSuggestCredentialFileNameSkipsUsed(t *testing.T) {
	chdirTemp(t)
	previousDir, previousExplicit := cfg.AuthDir, cfg.AuthExplicit
	cfg.AuthDir, cfg.AuthExplicit = "", false
	t.Cleanup(func() { cfg.AuthDir, cfg.AuthExplicit = previousDir, previousExplicit })
	for _, name := range []string{"workbuddy1.json", "workbuddy3.json", "workbuddy3.json.disabled", "other.json"} {
		if err := os.WriteFile(name, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got := suggestCredentialFileName(); got != "WB001.json" {
		t.Fatalf("旧版文件不占用 WB 编号，实际 %s", got)
	}
	path, err := resolveCredentialPath("WB003.json")
	if err != nil || writeAccountAuth(path, &StoredAuth{}, false) != nil {
		t.Fatal("无法创建新格式凭据", err)
	}
	if got := suggestCredentialFileName(); got != "WB004.json" {
		t.Fatalf("应从 WB003 递增，实际 %s", got)
	}
	if err := writeAccountAuth(path, &StoredAuth{}, false); err == nil {
		t.Fatal("不能覆盖扫码期间被占用的文件")
	}
	if got := strings.Join(collectConfiguredAuthPaths(), ","); got != "WB003.json,workbuddy1.json,workbuddy3.json" {
		t.Fatalf("新旧格式应同时加载: %s", got)
	}
	cfg.AuthDir = t.TempDir()
	for i := 1; i <= 999; i++ {
		if i == 2 {
			continue
		}
		if err := os.WriteFile(filepath.Join(cfg.AuthDir, fmt.Sprintf("WB%03d.json", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got := suggestCredentialFileName(); got != "WB002.json" {
		t.Fatalf("到 999 后应回填空号，实际 %s", got)
	}
	if err := os.WriteFile(filepath.Join(cfg.AuthDir, "WB002.json.disabled"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := suggestCredentialFileName(); got != "" {
		t.Fatalf("不应超过 999 或复用停用编号: %s", got)
	}
}

func TestWBLoginAndLegacyCredentialCoexist(t *testing.T) {
	isolatedGatewayConfig(t)
	chdirTemp(t)
	cfg.AuthExplicit, cfg.AuthDir = false, ""
	const legacy = `{"auth":{"accessToken":"synthetic-old"},"account":{"uid":"old"}}`
	if err := os.WriteFile("workbuddy12.json", []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	name := suggestCredentialFileName()
	auth := &StoredAuth{Auth: StoredTokens{AccessToken: "synthetic-new"}, Account: StoredAccount{UID: "new"}}
	if err := writeAccountAuth(name, auth, false); err != nil {
		t.Fatal(err)
	}
	accountMu.Lock()
	old := accounts
	accounts = nil
	accountMu.Unlock()
	t.Cleanup(func() { accountMu.Lock(); accounts = old; accountMu.Unlock() })
	if _, err := reloadAccountsResult("wb-test"); err != nil || len(accounts) != 2 {
		t.Fatalf("两种凭据应进入账号池: %v", err)
	}
	if _, err := deleteAccountCredential("WB001.json", "wb-test"); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile("workbuddy12.json"); err != nil || string(raw) != legacy || len(accounts) != 1 {
		t.Fatal("旧版凭据应保留原名、原内容并继续加载")
	}
}

func TestDeleteAccountCredentialGuardsAndRemoval(t *testing.T) {
	isolatedGatewayConfig(t)
	chdirTemp(t)
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "workbuddy7.json")
	if err := os.WriteFile(target, []byte(`{"auth":{"accessToken":"synthetic-not-a-token"},"account":{"uid":"u"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	accountMu.Lock()
	old := accounts
	accounts = []*Account{{Path: target, Auth: &StoredAuth{}}}
	accountMu.Unlock()
	t.Cleanup(func() { accountMu.Lock(); accounts = old; accountMu.Unlock() })

	// 目录不能被当成凭据删除。
	if err := os.Mkdir(filepath.Join(dir, "workbuddy9.json"), 0700); err != nil {
		t.Fatal(err)
	}
	accountMu.Lock()
	accounts = append(accounts, &Account{Path: filepath.Join(dir, "workbuddy9.json"), Auth: &StoredAuth{}})
	accountMu.Unlock()
	if _, err := deleteAccountCredential("workbuddy9.json", "delete-test"); err == nil {
		t.Fatal("目录必须被拒绝，不能递归删除")
	}

	for _, bad := range []string{"", "../x.json", "other.json", "missing.json"} {
		if _, err := deleteAccountCredential(bad, "delete-test"); err == nil {
			t.Fatalf("应拒绝删除: %q", bad)
		}
	}
	if _, err := deleteAccountCredential("workbuddy7.json", "delete-test"); err != nil {
		t.Fatalf("正常删除失败: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("凭据文件没有被删除")
	}
}

// 授权失效的账号会以 Disabled 条目留在账号池中（凭据文件可能已被删除，
// 只剩失效标记用于提示重新登录）。用户从网页显式删除时必须连账号条目一起移除，
// 否则网页和 CLI 都会一直显示已经删掉的 workbuddyN.json。
func TestDeleteAccountCredentialRemovesDisabledPhantom(t *testing.T) {
	isolatedGatewayConfig(t)
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "workbuddy9.json")
	marker := disabledMarker{
		Path: target, Reason: "上游鉴权失败 (HTTP 403)", Nickname: "synthetic-user",
	}
	raw, err := json.Marshal(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath(target), raw, 0600); err != nil {
		t.Fatal(err)
	}
	accountMu.Lock()
	old := accounts
	accounts = []*Account{{Path: target, Disabled: true, DisabledReason: marker.Reason, Nickname: marker.Nickname}}
	accountMu.Unlock()
	t.Cleanup(func() { accountMu.Lock(); accounts = old; accountMu.Unlock() })
	if err := writeStatusSnapshot(); err != nil {
		t.Fatal(err)
	}

	if _, err := deleteAccountCredential("workbuddy9.json", "delete-test"); err != nil {
		t.Fatalf("删除失效账号失败: %v", err)
	}
	accountMu.Lock()
	remaining := len(accounts)
	accountMu.Unlock()
	if remaining != 0 {
		t.Fatalf("失效账号应从账号池移除，剩余 %d 个", remaining)
	}
	if _, err := os.Stat(markerPath(target)); !os.IsNotExist(err) {
		t.Fatal("失效标记应被清除")
	}
	snap, err := readStatusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, acc := range snap.Accounts {
		if filepath.Base(acc.Path) == "workbuddy9.json" {
			t.Fatal("状态快照仍包含已删除的账号，网页会继续显示它")
		}
	}
}

func TestAccountAddEndpointValidatesInputWithoutUpstream(t *testing.T) {
	isolatedGatewayConfig(t)
	if err := applyGatewayConfig(gatewayFileConfig{AdminKey: "synthetic-account-admin"}); err != nil {
		t.Fatal(err)
	}
	chdirTemp(t)
	handler := newWebUIHandler()
	if got := adminRequest(handler, "GET", "/admin/api/account-add", "", ""); got.Code != 401 {
		t.Fatalf("未鉴权必须拒绝: %d", got.Code)
	}
	got := adminRequest(handler, "GET", "/admin/api/account-add", "synthetic-account-admin", "")
	if got.Code != 200 || !strings.Contains(got.Body.String(), "defaultFile") {
		t.Fatalf("读取默认名失败: %d %s", got.Code, got.Body.String())
	}
	if strings.Contains(got.Body.String(), "/") {
		t.Fatal("默认名不能回传目录信息")
	}
	for _, body := range []string{`{"site":"mars","file":"workbuddy1.json"}`,
		`{"site":"cn","file":"../workbuddy1.json"}`, `{"site":"cn","file":"other.json"}`} {
		got = adminRequest(handler, "POST", "/admin/api/account-add", "synthetic-account-admin", body)
		if got.Code != 400 {
			t.Fatalf("非法参数必须 400: %s -> %d %s", body, got.Code, got.Body.String())
		}
	}
	if err := os.WriteFile("workbuddy1.json", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	got = adminRequest(handler, "POST", "/admin/api/account-add", "synthetic-account-admin",
		`{"site":"cn","file":"workbuddy1.json"}`)
	if got.Code != 409 {
		t.Fatalf("同名凭据必须拒绝覆盖: %d %s", got.Code, got.Body.String())
	}
	got = adminRequest(handler, "POST", "/admin/api/account-delete", "synthetic-account-admin", `{"file":"../x.json"}`)
	if got.Code != 400 {
		t.Fatalf("删除越界路径必须 400: %d", got.Code)
	}
	got = adminRequest(handler, "DELETE", "/admin/api/account-delete", "synthetic-account-admin", "")
	// 管理写操作被同源 JSON POST 策略保护，DELETE 必须在进入业务前就被挡下。
	if got.Code == 200 {
		t.Fatalf("删除接口不应接受 DELETE: %d %s", got.Code, got.Body.String())
	}
}

func TestAccountAddDoneSuggestsNextAvailableFile(t *testing.T) {
	chdirTemp(t)
	s := &loginSession{ID: newLoginSessionID(), File: "WB001.json", status: "pending"}
	loginSessionsMu.Lock()
	loginSessions[s.ID] = s
	loginSessionsMu.Unlock()
	defer forgetLoginSession(s.ID)
	query := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		handleWebUIAccountAdd(rec, httptest.NewRequest(http.MethodGet, "/admin/api/account-add?id="+s.ID, nil))
		var data map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &data) != nil {
			t.Fatalf("login status: %d %s", rec.Code, rec.Body)
		}
		return data
	}
	if query()["defaultFile"] != nil {
		t.Fatal("等待扫码时不应切换凭据名")
	}
	if got := suggestCredentialFileName(); got != "WB002.json" {
		t.Fatalf("应跳过等待扫码的编号，实际 %s", got)
	}
	for _, name := range []string{s.File, "WB002.json.disabled", "workbuddy4.json"} {
		if err := os.WriteFile(name, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.finish("done", "", nil, s.File)
	if data := query(); data["savedAs"] != s.File || data["defaultFile"] != "WB003.json" {
		t.Fatalf("保存后应跳过已占用编号: %v", data)
	}
}

func TestLoginSessionSnapshotReportsRemainingTime(t *testing.T) {
	s := &loginSession{
		ID: "login-snapshot-test", Site: "cn", File: "workbuddy1.json",
		AuthURL: "https://example.test/login", status: "pending",
		deadline: time.Now().Add(90 * time.Second),
	}
	snap := s.snapshot()
	if snap["status"] != "pending" {
		t.Fatalf("初始状态应为 pending: %#v", snap)
	}
	remaining, ok := snap["remainingSeconds"].(int)
	if !ok || remaining < 85 || remaining > 90 {
		t.Fatalf("剩余时间异常: %#v", snap["remainingSeconds"])
	}

	s.finish("expired", "登录已超时，请重新获取登录接口", nil, "")
	snap = s.snapshot()
	if snap["status"] != "expired" {
		t.Fatalf("结束状态应为 expired: %#v", snap)
	}
	if got := snap["remainingSeconds"]; got != 0 {
		t.Fatalf("结束会话不应再显示剩余时间: %#v", got)
	}
}

func TestFinishedLoginSessionRetainedForWebPolling(t *testing.T) {
	oldRetention := loginSessionRetention
	loginSessionRetention = 40 * time.Millisecond
	t.Cleanup(func() { loginSessionRetention = oldRetention })

	s := &loginSession{
		ID: "login-retention-test", Site: "cn", File: "workbuddy1.json",
		status: "pending", deadline: time.Now().Add(-time.Second),
	}
	loginSessionsMu.Lock()
	loginSessions[s.ID] = s
	loginSessionsMu.Unlock()
	t.Cleanup(func() { forgetLoginSession(s.ID) })

	s.finish("expired", "登录已超时，请重新获取登录接口", nil, "")
	scheduleForgetLoginSession(s.ID)
	if findLoginSession(s.ID) == nil {
		t.Fatal("结束后的会话应立即仍可被网页轮询到终态")
	}

	time.Sleep(150 * time.Millisecond)
	if findLoginSession(s.ID) != nil {
		t.Fatal("超过保留时间后会话应被清理")
	}
}

func TestAccountAddEndpointReturnsExpiredStatus(t *testing.T) {
	isolatedGatewayConfig(t)
	if err := applyGatewayConfig(gatewayFileConfig{AdminKey: "synthetic-account-admin"}); err != nil {
		t.Fatal(err)
	}
	s := &loginSession{
		ID: "login-expired-endpoint", Site: "cn", File: "workbuddy1.json",
		status: "expired", deadline: time.Now().Add(-time.Minute),
	}
	loginSessionsMu.Lock()
	loginSessions[s.ID] = s
	loginSessionsMu.Unlock()
	t.Cleanup(func() { forgetLoginSession(s.ID) })

	handler := newWebUIHandler()
	got := adminRequest(handler, "GET", "/admin/api/account-add?id="+s.ID, "synthetic-account-admin", "")
	if got.Code != 200 {
		t.Fatalf("查询已结束会话应返回 200: %d %s", got.Code, got.Body.String())
	}
	if !strings.Contains(got.Body.String(), `"status":"expired"`) {
		t.Fatalf("网页轮询应能读到 expired 终态: %s", got.Body.String())
	}
	if !strings.Contains(got.Body.String(), `"remainingSeconds":0`) {
		t.Fatalf("已结束会话不应返回剩余时间: %s", got.Body.String())
	}
}

func TestBeginAccountLoginCNUsesCLI21913Headers(t *testing.T) {
	chdirTemp(t)
	var mu sync.Mutex
	var stateQuery string
	var stateHeaders, pollHeaders, acctHeaders http.Header
	done := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			stateQuery = r.URL.RawQuery
			stateHeaders = r.Header.Clone()
			_, _ = w.Write([]byte(`{"code":0,"data":{"state":"st-1","authUrl":"https://www.codebuddy.cn/login?state=st-1"}}`))
		case "/v2/plugin/auth/token":
			pollHeaders = r.Header.Clone()
			_, _ = w.Write([]byte(`{"code":0,"data":{"accessToken":"tok-new","refreshToken":"ref-new","expiresIn":3600,"domain":"www.codebuddy.cn"}}`))
		case "/v2/plugin/login/account":
			acctHeaders = r.Header.Clone()
			_, _ = w.Write([]byte(`{"code":0,"data":{"uid":"u-1","nickname":"nick"}}`))
			select {
			case done <- struct{}{}:
			default:
			}
		default:
			t.Errorf("unexpected login path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldBase, oldClient := profileCN.Base, cfg.HttpClient
	profileCN.Base, cfg.HttpClient = srv.URL, srv.Client()
	t.Cleanup(func() { profileCN.Base, cfg.HttpClient = oldBase, oldClient })

	target := filepath.Join(t.TempDir(), "workbuddy-login-test.json")
	sess, err := beginAccountLogin("cn", target, false)
	if err != nil {
		t.Fatalf("beginAccountLogin failed: %v", err)
	}
	defer sess.cancel()

	if stateQuery != "platform=CLI" {
		t.Fatalf("state query=%q want platform=CLI", stateQuery)
	}
	if !strings.Contains(sess.AuthURL, "version=2.191.3") {
		t.Fatalf("AuthURL missing version=2.191.3: %s", sess.AuthURL)
	}
	if stateHeaders.Get("User-Agent") != "CLI/2.191.3 CodeBuddy/2.191.3" ||
		stateHeaders.Get("X-Client-Platform") != "linux" ||
		stateHeaders.Get("X-Client-Product") != "CodeBuddy" ||
		stateHeaders.Get("X-Device-Id") == "" ||
		stateHeaders.Get("X-Channel-Device-Id") == "" ||
		stateHeaders.Get("X-Device-Name") == "" ||
		stateHeaders.Get("Origin") != "" {
		t.Fatalf("unexpected state headers: %+v", stateHeaders)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("login polling did not finish in time")
	}
	mu.Lock()
	defer mu.Unlock()
	if pollHeaders.Get("User-Agent") != "CLI/2.191.3 CodeBuddy/2.191.3" ||
		pollHeaders.Get("X-Client-Platform") != "linux" ||
		pollHeaders.Get("X-Device-Id") != "" ||
		pollHeaders.Get("X-Channel-Device-Id") != "" ||
		pollHeaders.Get("X-Device-Name") != "" {
		t.Fatalf("unexpected poll headers: %+v", pollHeaders)
	}
	if acctHeaders.Get("Authorization") != "Bearer tok-new" ||
		acctHeaders.Get("X-Client-Platform") != "linux" ||
		acctHeaders.Get("X-Domain") != "www.codebuddy.cn" ||
		acctHeaders.Get("Origin") != "" {
		t.Fatalf("unexpected acct headers: %+v", acctHeaders)
	}
}
