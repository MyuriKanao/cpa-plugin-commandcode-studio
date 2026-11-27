package main

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// quotaWords are the words of a refusal that already says it is about money
// or limits.
var quotaWords = regexp.MustCompile(`(?i)quota|insufficient|balance|credit|billing|exceeded|rate.?limit|usage.?limit|limit.?reached|hit your .*limit|limit.{0,24}resets|too many requests|overloaded|余额|额度|欠费|限流|频率|套餐|用量|上限`)

var leadingStatus = regexp.MustCompile(`^\s*(\d{3})\b`)

// refusalText is the message of an upstream error body: JSON error objects of
// either API, or the text as it came.
func refusalText(status int, text string) string {
	msg := ""
	if j, err := jsonObject([]byte(text)); err == nil {
		switch e := j["error"].(type) {
		case map[string]any:
			msg = str(e["message"])
			if msg == "" {
				msg = string(encodeJSON(e))
			}
		case string:
			msg = e
		}
		if msg == "" {
			msg = str(j["message"])
		}
		if msg == "" {
			msg = str(j["detail"])
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(text)
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	if msg == "" {
		msg = "status " + strconv.Itoa(status)
	}
	return truncateRunes(msg, 600)
}

// ccFailure is the error a Command Code refusal stands for, with the status
// CPA should act on: plan refusals are 403, spent credits 402 and usage
// windows 429, so CPA cools the account down as it should.
func ccFailure(status int, text string) error {
	msg := refusalText(status, text)
	code := ""
	lower := strings.ToLower(msg)
	switch {
	case strings.HasPrefix(msg, "MODEL_NOT_IN_PLAN:"):
		status, code = 403, "model_not_in_plan"
		msg = "Model not in plan: " + strings.TrimSpace(strings.TrimPrefix(msg, "MODEL_NOT_IN_PLAN:"))
	case strings.Contains(lower, "model_not_in_plan"):
		status, code = 403, "model_not_in_plan"
	case strings.Contains(lower, "premium_credits_exhausted") || strings.Contains(lower, "insufficient credits"):
		status, code = 402, "insufficient_credits"
		msg = strings.TrimSpace(strings.Replace(msg, "PREMIUM_CREDITS_EXHAUSTED:", "", 1))
		if !quotaWords.MatchString(msg) {
			msg = "out of credits: " + msg
		}
	case strings.Contains(lower, "rate_limited") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "window_limit"):
		if status < 400 || status == 500 {
			status = 429
		}
		code = "rate_limited"
	case strings.Contains(lower, "cmd_zdr_no_providers"):
		code = "cmd_zdr_no_providers"
	}
	if status < 400 || status > 599 {
		status = 502
	}
	if code == "" {
		return failure(status, msg)
	}
	return coded(status, code, msg)
}

// streamError is the error of an error line inside a reply stream.
func streamError(v any) error {
	msg, status, kind := "", 0, ""
	switch t := v.(type) {
	case string:
		msg = t
	case map[string]any:
		msg = str(t["message"])
		if inner := object(t["error"]); inner != nil {
			msg = firstNonEmpty(msg, str(inner["message"]))
			kind = str(inner["type"])
		}
		kind = firstNonEmpty(str(t["type"]), kind)
		for _, k := range []string{"statusCode", "status", "code"} {
			if n := intOf(t[k]); n >= 400 && n <= 599 {
				status = int(n)
				break
			}
		}
		if msg == "" {
			msg = string(encodeJSON(t))
		}
	default:
		msg = string(encodeJSON(v))
	}
	if i := strings.IndexByte(msg, '{'); i >= 0 {
		if m := leadingStatus.FindStringSubmatch(msg[:i]); m != nil {
			if n, _ := strconv.Atoi(m[1]); n >= 400 {
				status = n
			}
		}
		if j, err := jsonObject([]byte(msg[i:])); err == nil {
			if inner := object(j["error"]); inner != nil {
				if m := str(inner["message"]); m != "" {
					msg = m
				}
				kind = firstNonEmpty(str(inner["type"]), kind)
			}
		}
	}
	if status == 0 {
		status = 500
	}
	err := ccFailure(status, msg)
	if kind == "cmd_zdr_no_providers" {
		return coded(422, kind, err.Error())
	}
	return err
}

// claudeStreamError is the error of an Anthropic "error" event.
func claudeStreamError(m map[string]any) error {
	e := object(m["error"])
	status := map[string]int{
		"invalid_request_error": 400,
		"authentication_error":  401,
		"billing_error":         402,
		"permission_error":      403,
		"not_found_error":       404,
		"request_too_large":     413,
		"rate_limit_error":      429,
		"api_error":             502,
		"overloaded_error":      503,
	}[str(e["type"])]
	if status == 0 {
		status = 502
	}
	return ccFailure(status, firstNonEmpty(str(e["message"]), string(encodeJSON(m))))
}
