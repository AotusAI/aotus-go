package aotus

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIError is a non-2xx answer from an Aotus API. The typed errors below
// (InsufficientBalanceError, SpendCapError, PlanRequiredError) unwrap to it,
// so errors.As(err, &apiErr) matches every refusal.
type APIError struct {
	Status  int
	Type    string // "insufficient_balance", "plan_required", "rate_limit", ...
	Code    string // "balance_exhausted", "no_plan", "capuchin_limit", ...
	Reason  string // billing's reason when it differs from Code ("no_balance", "member_cap")
	Message string
	// Body is the decoded "error" object (or the whole body), for fields the
	// SDK has no name for.
	Body map[string]any
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = http.StatusText(e.Status)
	}
	if e.Message == "" {
		return fmt.Sprintf("aotus: HTTP %d %s", e.Status, code)
	}
	return fmt.Sprintf("aotus: HTTP %d %s: %s", e.Status, code, e.Message)
}

// InsufficientBalanceError (402): the plan's allowance and the credits are
// used up (Code "balance_exhausted"). No plan is a PlanRequiredError.
type InsufficientBalanceError struct {
	*APIError
	PlanUsedMicros int64
	CreditsMicros  int64
	UpgradeURL     string // absolute
	AddCreditsURL  string // absolute
}

// NeedsPlan reports whether choosing (or fixing) a plan is the way out, rather
// than buying credits.
func (e *InsufficientBalanceError) NeedsPlan() bool {
	switch e.Code {
	case "no_plan", "payment_failed", "feature_not_in_plan", "plan_required":
		return true
	}
	return false
}

func (e *InsufficientBalanceError) Unwrap() error { return e.APIError }

// SpendCapError (429, and the 402 member cap): a limit, not money left. Code
// "concurrency_limit" is too many requests at once. Code
// "capuchin_limit" is a full included-Capuchin window (Window "5h", "week" or
// "month", until ResetAt); "member_cap" is the monthly limit a team admin set.
type SpendCapError struct {
	*APIError
	Window        string
	ResetAt       time.Time // zero when the server sent none
	RetryAfter    time.Duration
	CanUseCredits bool
}

func (e *SpendCapError) Unwrap() error { return e.APIError }

// parseAPIError maps a refused response to the SDK's error types.
func parseAPIError(resp *http.Response, body []byte) error {
	e := &APIError{Status: resp.StatusCode}
	var top map[string]any
	if json.Unmarshal(body, &top) == nil {
		switch v := top["error"].(type) {
		case map[string]any:
			e.Body = v
		case string:
			e.Message, e.Body = v, top
		default:
			e.Body = top
		}
	} else {
		e.Message = strings.TrimSpace(string(body))
		if len(e.Message) > 300 {
			e.Message = e.Message[:300]
		}
	}
	str := func(k string) string { s, _ := e.Body[k].(string); return s }
	num := func(k string) int64 { f, _ := e.Body[k].(float64); return int64(f) }
	e.Type, e.Code, e.Reason = str("type"), str("code"), str("reason")
	if m := str("message"); m != "" {
		e.Message = m
	}
	if e.Reason == "" {
		e.Reason = resp.Header.Get("X-Aotus-Billing-Reason")
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests || e.Code == "member_cap" || e.Code == "spend_cap":
		s := &SpendCapError{APIError: e, Window: str("window"), CanUseCredits: e.Body["can_use_credits"] == true}
		if s.Window == "" {
			s.Window = resp.Header.Get("X-Aotus-Capuchin-Limit")
		}
		if t, err := time.Parse(time.RFC3339, str("reset_at")); err == nil {
			s.ResetAt = t
		}
		if sec, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && sec > 0 {
			s.RetryAfter = time.Duration(sec) * time.Second
		}
		return s
	case resp.StatusCode == http.StatusPaymentRequired && e.Reason == "member_cap":
		// The team admin's monthly cap: billing answers 402, but it is a cap.
		return &SpendCapError{APIError: e, Window: "month"}
	case (resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusForbidden) &&
		(e.Type == "plan_required" || e.Code == "plan_required" || e.Code == "no_plan" || e.Code == "feature_not_in_plan" || e.Code == "payment_failed"):
		// Same mapping as the TypeScript and Python SDKs: no plan (or one that
		// lacks the feature, or whose payment failed) is PlanRequiredError.
		return &PlanRequiredError{
			Plan: PlanRequired{Code: e.Code, Title: str("title"), Message: e.Message, RequiredPlan: str("required_plan"), UpgradeURL: str("upgrade_url")},
			api:  e,
		}
	case resp.StatusCode == http.StatusPaymentRequired:
		return &InsufficientBalanceError{
			APIError:       e,
			PlanUsedMicros: num("plan_used_micros"),
			CreditsMicros:  num("credits_micros"),
			UpgradeURL:     absoluteURL(str("upgrade_url")),
			AddCreditsURL:  absoluteURL(str("add_credits_url")),
		}
	}
	return e
}

func absoluteURL(u string) string {
	if strings.HasPrefix(u, "/") {
		return "https://aotus.ai" + u
	}
	return u
}
