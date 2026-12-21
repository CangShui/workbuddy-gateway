package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
)

func refreshRejectedAccess(ctx context.Context, acc *Account, sent *StoredAuth, round uint64, trace string) bool {
	if sent == nil || sent.Auth.AccessToken == "" || !tryAccountLockWithContext(ctx, acc.lock.TryLock) {
		return false
	}
	defer acc.lock.Unlock()
	accountMu.Lock()
	current := acc.Auth
	disabled := acc.Disabled
	accountMu.Unlock()
	if disabled || current == nil || current.Account.UID != sent.Account.UID || current.Edition != sent.Edition {
		return false
	}
	if current.Auth.AccessToken != sent.Auth.AccessToken {
		return current.Auth.AccessToken != ""
	}
	if acc.refreshRound != round || refreshAccountTokenLocked(acc, "上游401", trace) != nil {
		return false
	}
	accountMu.Lock()
	defer accountMu.Unlock()
	return !acc.Disabled && acc.Auth != nil && acc.Auth.Account.UID == sent.Account.UID &&
		acc.Auth.Edition == sent.Edition && acc.Auth.Auth.AccessToken != "" && acc.Auth.Auth.AccessToken != sent.Auth.AccessToken
}

var bearerError = regexp.MustCompile(`(?i)(?:^|,)\s*error\s*=\s*(?:"(invalid_token|invalid_request|insufficient_scope)"|(invalid_token|invalid_request|insufficient_scope))\s*(?:,|$)`)

// 只记录标准错误类别，不输出原始响应头。访问令牌被拒不等于续期凭据已失效。
func authChallengeCode(header http.Header) string {
	values := header.Values("WWW-Authenticate")
	if len(values) == 0 {
		return "missing"
	}
	for _, value := range values {
		scheme, params, _ := strings.Cut(strings.TrimSpace(value), " ")
		if strings.EqualFold(scheme, "Bearer") {
			if m := bearerError.FindStringSubmatch(params); m != nil {
				return strings.ToLower(m[1] + m[2])
			}
		}
	}
	return "other"
}

func logAuthChallenge(resp *http.Response, traceID string) {
	if resp.StatusCode == http.StatusUnauthorized {
		log.Printf("[上游鉴权] traceId=%s HTTP=401 challenge=%s", traceID, authChallengeCode(resp.Header))
	}
}

func isUpstreamJSONAuthFailure(status int, err error) bool {
	var upstream *upstreamJSONError
	return errors.As(err, &upstream) && isAuthFailure(status, string(upstream.body))
}

// 续期错误可能含敏感信息，只返回数字业务码和固定分类。
func refreshRejectionCode(err error) string {
	var upstream *upstreamJSONError
	var env struct { Code json.Number `json:"code"` }
	if errors.As(err, &upstream) && json.Unmarshal(upstream.body, &env) == nil {
		if code, e := env.Code.Int64(); e == nil && code > 0 && code < 1000000 {
			return env.Code.String()
		}
	}
	return "unknown"
}

func refreshRejectionReason(err error) string {
	var upstream *upstreamJSONError
	if errors.As(err, &upstream) {
		body := strings.ToLower(string(upstream.body))
		for _, reason := range []string{"refresh token revoked", "offline user session not found", "token is not active", "invalid_grant", "invalid token"} {
			if strings.Contains(body, reason) { return reason }
		}
	}
	return "unspecified"
}

// isAuthFailure 只识别上游明确返回的凭据失效信号，不按 HTTP 401/403 推断。
func isAuthFailure(status int, body string) bool {
	if status < 200 || status >= 500 {
		return false
	}
	body = strings.TrimSpace(body)
	if body == "" || body[0] == '<' {
		return false
	}
	if body[0] != '{' {
		return hasAuthFailureMessage(body, false)
	}
	// 11140 由独立的风控分支处理，同一码也可能表示内容审核或模型限流。
	if parseRestrictionEnvelope([]byte(body)).usesCode() {
		return false
	}
	return authFailureInEnvelope([]byte(body))
}

func authFailureInEnvelope(raw json.RawMessage) bool {
	var envelope struct {
		Code             json.RawMessage `json:"code"`
		Msg              string          `json:"msg"`
		Message          string          `json:"message"`
		Error            json.RawMessage `json:"error"`
		ErrorDescription string          `json:"error_description"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		var message string
		return json.Unmarshal(raw, &message) == nil && hasAuthFailureMessage(message, false)
	}
	code := string(envelope.Code)
	return code == "12153" || code == `"12153"` ||
		hasAuthFailureMessage(envelope.Msg, true) ||
		hasAuthFailureMessage(envelope.Message, true) ||
		hasAuthFailureMessage(envelope.ErrorDescription, true) ||
		(len(envelope.Error) > 0 && authFailureInEnvelope(envelope.Error))
}

func hasAuthFailureMessage(message string, structured bool) bool {
	message = strings.ToLower(strings.TrimSpace(message))
	for _, signal := range []string{
		"invalid token", "invalid_grant", "token is not active", "refresh token revoked",
		"offline user session not found", "登录已过期", "登录失效", "登录失效，请重新登录", "token 已失效",
	} {
		if message == signal || (structured && strings.Contains(message, signal)) {
			return true
		}
	}
	return false
}
