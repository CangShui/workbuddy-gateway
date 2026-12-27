package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// 国际站（WorkBuddy AI）个人签到与国内站单步领取不同：
//  1. POST {Origin}/billing/meter/checkin-activity-status  {}  只读探测活动状态
//  2. 仅当活动开放（data.active=true）且今日未签（data.today_checked_in=false）时，
//     POST {Origin}/v2/billing/meter/daily-checkin  {}         发送一次领取请求
//
// 契约依据：官方《签到领积分》文档（国际站个人版，每日一次，自然月累计 3/7/14 天阶梯奖励
// 随当天签到自动发放，无需额外领取），以及同类项目 TraeWorkAssistant
// （src-tauri/src/tasks/buddy_ai_checkin.rs）与 L0NE-6/WorkBuddy-Daily
// （workbuddy_intl_daily.py）的实测实现。两处同源实现均确认上述两个路径与字段；
// 国内站不使用这些路径，保持原有单请求流程不变。
//
// 本网关只完成每日签到本身：不模拟聊天、不发送活跃上报、不代做任务或额外领奖。

const (
	// 国际站签到接口沿用网页控制台身份：Bearer + X-User-Id + 浏览器 UA，不携带桌面 X-IDE-* 指纹。
	intlCheckinUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	checkinBodyLimit     = 1 << 20
)

// checkinProtocolError 表示上游返回了无法安全判定的成功/状态结构。
// 文案为本地固定说明，不包含上游原文，可以安全写入状态文件。
type checkinProtocolError struct{ reason string }

func (e checkinProtocolError) Error() string { return e.reason }

// checkinPendingError 表示领取请求仍在处理中（HTTP 429 + 业务码 10001）。
// 本次不重复提交，留给当天原有的重试窗口先回查状态再决定是否领取。
type checkinPendingError struct{ status, code int }

func (e checkinPendingError) Error() string {
	return "上游正在处理同一笔领取；今天重试窗口会先回查签到状态"
}

type intlCheckinEnvelope struct {
	Code    *int            `json:"code"`
	Msg     string          `json:"msg"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type intlCheckinActivity struct {
	Active              *bool `json:"active"`
	TodayCheckedIn      *bool `json:"today_checked_in"`
	TodayCheckedInCamel *bool `json:"todayCheckedIn"`
}

// newIntlCheckinRequest 构造国际站签到请求。凭证只写入请求头，不写日志。
func newIntlCheckinRequest(ctx context.Context, prof *upstreamProfile, auth *StoredAuth, targetURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Origin", prof.Origin)
	req.Header.Set("Referer", prof.Origin+"/")
	req.Header.Set("User-Agent", intlCheckinUserAgent)
	req.Header.Set("Authorization", "Bearer "+auth.Auth.AccessToken)
	if auth.Account.UID != "" {
		req.Header.Set("X-User-Id", auth.Account.UID)
	}
	if auth.Auth.Domain != "" {
		req.Header.Set("X-Domain", auth.Auth.Domain)
	}
	return req, nil
}

// intlCheckinPost 单次发送并读取有上限的响应；不自动跟随重定向、不自动重试网络请求。
func intlCheckinPost(client *http.Client, req *http.Request, trace, stage, targetKey string) ([]byte, int, error) {
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[每日签到] traceId=%s 阶段=%s 请求异常 账号标识=%s 错误类型=%s 耗时=%s 结果=失败 说明=保留原账号状态，是否再试仅由当天计划决定",
			trace, stage, targetKey[:12], debugErrorType(err), time.Since(started).Round(time.Millisecond))
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, checkinBodyLimit+1))
	if err != nil {
		log.Printf("[每日签到] traceId=%s 阶段=%s 响应读取 账号标识=%s HTTP=%d 错误类型=%s 耗时=%s 结果=失败 说明=响应未完整读取，不判定成功",
			trace, stage, targetKey[:12], resp.StatusCode, debugErrorType(err), time.Since(started).Round(time.Millisecond))
		return nil, resp.StatusCode, err
	}
	if len(raw) > checkinBodyLimit {
		log.Printf("[每日签到] traceId=%s 阶段=%s 响应读取 账号标识=%s HTTP=%d 耗时=%s 结果=失败 原因=响应超过大小上限 说明=不解析、不判定成功",
			trace, stage, targetKey[:12], resp.StatusCode, time.Since(started).Round(time.Millisecond))
		return nil, resp.StatusCode, checkinProtocolError{reason: "签到响应超出大小上限；未确认成功"}
	}
	return raw, resp.StatusCode, nil
}

func intlEnvelopeCode(code *int) int {
	if code == nil {
		return -1
	}
	return *code
}

func isIntlAlreadyCheckedInMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "已签") || strings.Contains(msg, "已领") || strings.Contains(lower, "already")
}

func isIntlClaimInFlight(status int, code int, msg string) bool {
	if status != http.StatusTooManyRequests || code != 10001 {
		return false
	}
	msg = strings.TrimSpace(msg)
	return msg == "请求处理中" || msg == "请求处理中，请勿重复操作"
}

// checkinIntlAccountWithTrace 执行一次国际站签到尝试（最多一次状态探测 + 一次条件领取）。
// 返回 ok（领取成功）/ already（上游确认今日已签）/ inactive（活动未开放，未领取）/ failed。
func checkinIntlAccountWithTrace(ctx context.Context, prof *upstreamProfile, auth *StoredAuth, targetKey, trace string) (string, error) {
	client := *cfg.HttpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// ── 第一步：只读探测活动状态 ──────────────────────────────────────────────
	req, err := newIntlCheckinRequest(ctx, prof, auth, prof.checkinActivityStatusURL())
	if err != nil {
		return "failed", err
	}
	log.Printf("[每日签到] traceId=%s 阶段=国际站活动探测 方法=POST 路径=%s 账号标识=%s 说明=先确认活动开放且今日未签，再决定是否领取；单次发送，不自动重试",
		trace, "/billing/meter/checkin-activity-status", targetKey[:12])
	raw, status, err := intlCheckinPost(&client, req, trace, "国际站活动探测", targetKey)
	if err != nil {
		return "failed", err
	}
	var probe intlCheckinEnvelope
	parseErr := json.Unmarshal(raw, &probe)
	probeCode := intlEnvelopeCode(probe.Code)
	log.Printf("[每日签到] traceId=%s 阶段=国际站活动探测 响应校验 HTTP=%d 业务码=%d 解析成功=%t 说明=仅接受 HTTP 2xx 且业务码为 0 的状态结果",
		trace, status, probeCode, parseErr == nil)
	if parseErr != nil || status < 200 || status >= 300 || probeCode != 0 {
		if parseErr != nil {
			return "failed", checkinProtocolError{reason: "签到活动状态响应无法解析；未发送领取请求"}
		}
		return "failed", checkinRequestError{status: status, code: probeCode}
	}
	var activity intlCheckinActivity
	if err := json.Unmarshal(probe.Data, &activity); err != nil {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动探测 字段校验 结果=失败 原因=data 结构无法解析 说明=不发送领取请求", trace)
		return "failed", checkinProtocolError{reason: "签到活动状态数据无法解析；未发送领取请求"}
	}
	if activity.Active == nil {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动探测 字段校验 结果=失败 原因=缺少 active 字段 说明=不将缺失字段当作未签或已签，不发送领取请求", trace)
		return "failed", checkinProtocolError{reason: "签到活动状态缺少开放标记；未发送领取请求"}
	}
	if !*activity.Active {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动状态 结果=活动未开启 说明=未开放时正常记录为未签，不发送领取请求，也不按失败重试", trace)
		return "inactive", nil
	}
	checked := activity.TodayCheckedIn
	if checked == nil {
		checked = activity.TodayCheckedInCamel
	}
	if checked == nil {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动探测 字段校验 结果=失败 原因=活动开放但缺少今日签到标记 说明=无法确认是否已签，不冒领", trace)
		return "failed", checkinProtocolError{reason: "签到活动状态缺少今日签到标记；未发送领取请求"}
	}
	if *checked {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动状态 结果=今日已签 说明=上游确认今天已领取，跳过领取请求", trace)
		return "already", nil
	}

	// ── 第二步：活动开放且今日未签，发送一次领取 ───────────────────────────────
	req, err = newIntlCheckinRequest(ctx, prof, auth, prof.dailyCheckinURL())
	if err != nil {
		return "failed", err
	}
	log.Printf("[每日签到] traceId=%s 阶段=国际站领取 方法=POST 路径=%s 账号标识=%s 说明=活动已开放且今日未签，单次发送，不记录凭据或响应原文",
		trace, "/v2/billing/meter/daily-checkin", targetKey[:12])
	raw, status, err = intlCheckinPost(&client, req, trace, "国际站领取", targetKey)
	if err != nil {
		return "failed", err
	}
	var claim intlCheckinEnvelope
	parseErr = json.Unmarshal(raw, &claim)
	claimCode := intlEnvelopeCode(claim.Code)
	message := claim.Msg
	if message == "" {
		message = claim.Message
	}
	log.Printf("[每日签到] traceId=%s 阶段=国际站领取 响应校验 HTTP=%d 业务码=%d 解析成功=%t 说明=成功只认 2xx+业务码0；重复领取只认 400/409 的已签文案或 2xx 空结果 null",
		trace, status, claimCode, parseErr == nil)
	if parseErr == nil && status >= 200 && status < 300 && claimCode == 0 {
		return "ok", nil
	}
	if status >= 200 && status < 300 && strings.TrimSpace(string(raw)) == "null" {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动状态 结果=今日已签 说明=领取接口返回空结果 null，按幂等已签处理", trace)
		return "already", nil
	}
	if parseErr == nil && (status == http.StatusBadRequest || status == http.StatusConflict) && isIntlAlreadyCheckedInMessage(message) {
		log.Printf("[每日签到] traceId=%s 阶段=国际站活动状态 结果=今日已签 HTTP=%d 业务码=%d 说明=领取接口明确提示已签到或已领取，按幂等成功处理", trace, status, claimCode)
		return "already", nil
	}
	if parseErr == nil && isIntlClaimInFlight(status, claimCode, message) {
		log.Printf("[每日签到] traceId=%s 阶段=国际站领取 结果=处理中 HTTP=%d 业务码=%d 说明=同一领取仍在处理中，本次不重复提交，今日重试窗口先回查状态", trace, status, claimCode)
		return "failed", checkinPendingError{status: status, code: claimCode}
	}
	if parseErr != nil {
		return "failed", checkinProtocolError{reason: "签到领取响应无法解析；未确认成功"}
	}
	return "failed", checkinRequestError{status: status, code: claimCode}
}
