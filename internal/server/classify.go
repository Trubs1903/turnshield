package server

import (
	"strconv"
	"strings"
)

// classifyUpstreamError names an upstream failure once so logs, metrics and the
// admin surface agree. Without it every fault looked like "upstream returned an
// error" and the cause had to be guessed from a status code and a body dump.
func classifyUpstreamError(status int, body []byte) string {
	lower := strings.ToLower(string(body))
	switch {
	case strings.Contains(lower, "request_loop_detected"), strings.Contains(lower, "loop detected"):
		return "loop_guard"
	case strings.Contains(lower, "openai_low_cache_paused"), strings.Contains(lower, "low_cache"):
		return "cache_pause"
	case strings.Contains(lower, "model_not_found"), strings.Contains(lower, "not supported by any configured account"), strings.Contains(lower, "model not found"):
		return "model_missing"
	case strings.Contains(lower, "user_inactive"), strings.Contains(lower, "user account is not active"), strings.Contains(lower, "account is not active"):
		return "auth"
	case strings.Contains(lower, "insufficient dedicated balance"), strings.Contains(lower, "insufficient balance"),
		strings.Contains(lower, "billing"), strings.Contains(lower, "insufficient_quota"),
		strings.Contains(lower, "insufficient quota"), strings.Contains(lower, "exceeded your current quota"),
		strings.Contains(lower, "channel not available"), strings.Contains(lower, "no available channel"):
		return "billing"
	case status == 429, strings.Contains(lower, "rate limit"), strings.Contains(lower, "rate_limit"):
		return "rate_limit"
	case status == 401 || status == 403:
		return "auth"
	case strings.Contains(lower, "upstream_error"), strings.Contains(lower, "service temporarily unavailable"),
		strings.Contains(lower, "temporarily unavailable"), strings.Contains(lower, "overloaded"):
		return "relay_fault"
	case status >= 500:
		return "relay_" + strconv.Itoa(status)
	case status >= 400:
		return "client_error"
	case status >= 300:
		return "upstream_redirect"
	}
	return "other"
}
