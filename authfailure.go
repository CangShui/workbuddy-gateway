package main

import (
	"encoding/json"
	"errors"
	"strings"
)

func isUpstreamJSONAuthFailure(status int, err error) bool {
	var upstream *upstreamJSONError
	return errors.As(err, &upstream) && isAuthFailure(status, string(upstream.body))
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
