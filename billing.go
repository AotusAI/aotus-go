package aotus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

const (
	// DefaultAPIURL is the platform API (accounts, billing, usage).
	DefaultAPIURL = "https://api.aotus.ai"
	// DefaultBillingURL serves the public price list.
	DefaultBillingURL = "https://billing.aotus.ai"
)

// The billing and usage calls (plan 14 E5). They act for the signed-in user
// on one organization: Options.OrgID, AOTUS_ORG_ID, or else the user's first
// paid organization from /v1/me.
//
// Auth: these routes take a user access token (the CLI's `aotus auth login`
// token, Options.AccessToken or AOTUS_ACCESS_TOKEN). An aotus_live_ API key is
// refused there (401) today; it still works for models and runs.

// BillingService is client.Billing.
type BillingService struct {
	c          *apiCaller
	Credits    *CreditsService
	AutoReload *AutoReloadService
}

// CreditsService is client.Billing.Credits.
type CreditsService struct{ c *apiCaller }

// AutoReloadService is client.Billing.AutoReload.
type AutoReloadService struct{ c *apiCaller }

// UsageService is client.Usage.
type UsageService struct{ c *apiCaller }

// AutoReloadSettings tops credits up when they fall below Threshold.
type AutoReloadSettings struct {
	Enabled        bool `json:"enabled"`
	ThresholdCents int  `json:"threshold_cents"`
	AmountCents    int  `json:"amount_cents"`
	// MonthlyLimitCents caps reloads per month; nil = no limit.
	MonthlyLimitCents *int `json:"monthly_limit_cents"`
	// Read only.
	HasPaymentMethod       bool `json:"has_payment_method,omitempty"`
	ReloadedThisMonthCents int  `json:"reloaded_this_month_cents,omitempty"`
}

// CapuchinWindow is one included-Capuchin meter (5h, week, month): a
// percentage and a reset time, never a dollar limit.
type CapuchinWindow struct {
	UsedPercent float64 `json:"used_percent"`
	ResetAt     string  `json:"reset_at,omitempty"`
}

// BillingSummary is the plan, allowance, credits and Capuchin meters.
// Money is in micros (1 USD = 1,000,000).
type BillingSummary struct {
	Plan                string              `json:"plan"`
	PlanName            string              `json:"plan_name"`
	AccountState        string              `json:"account_state"`
	BillingInterval     string              `json:"billing_interval,omitempty"`
	PeriodStart         string              `json:"period_start,omitempty"`
	NextResetAt         string              `json:"next_reset_at,omitempty"`
	RenewsAt            string              `json:"renews_at,omitempty"`
	AllowanceMicros     int64               `json:"allowance_micros"`
	AllowanceUsedMicros int64               `json:"allowance_used_micros"`
	AllowanceLeftMicros int64               `json:"allowance_left_micros"`
	CreditsMicros       int64               `json:"credits_micros"`
	GrantsMicros        int64               `json:"grants_micros"`
	HeldMicros          int64               `json:"held_micros"`
	AvailableMicros     int64               `json:"available_micros"`
	MemberCapMicros     int64               `json:"member_cap_micros,omitempty"`
	AutoReload          *AutoReloadSettings `json:"auto_reload,omitempty"`
	Capuchin            struct {
		UseCreditsAfterLimit bool                      `json:"use_credits_after_limit"`
		MonthScope           string                    `json:"month_scope"`
		Pace                 string                    `json:"pace"`
		Windows              map[string]CapuchinWindow `json:"windows"`
	} `json:"capuchin"`
}

// ModelPrice is a price per million tokens, in micros.
type ModelPrice struct {
	Model             string `json:"model"`
	InputMicros       int64  `json:"input_micros"`
	OutputMicros      int64  `json:"output_micros"`
	CachedInputMicros int64  `json:"cached_input_micros"`
	UpdatedAt         string `json:"updated_at,omitempty"`
}

// CreditPurchase is a started credit purchase. Status "completed" means the
// credits are there; otherwise pay it with Stripe using ClientSecret, or
// finish it at https://aotus.ai/dashboard/billing?credits=1.
type CreditPurchase struct {
	PurchaseID            any    `json:"purchase_id"`
	Status                string `json:"status"`
	PaymentIntentID       string `json:"payment_intent_id,omitempty"`
	ClientSecret          string `json:"client_secret,omitempty"`
	CreditsRemainingCents int    `json:"credits_remaining_cents,omitempty"`
}

// UsageRow is what paid for one model's requests.
type UsageRow struct {
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	IncludedRequests int64  `json:"included_requests"` // included Capuchin, price 0
	AllowanceMicros  int64  `json:"allowance_micros"`
	GrantMicros      int64  `json:"grant_micros"`
	CreditsMicros    int64  `json:"credits_micros"`
}

// UsageReport is client.Usage.List's answer.
type UsageReport struct {
	From   string     `json:"from"`
	To     string     `json:"to"`
	Models []UsageRow `json:"models"`
}

// Summary returns the plan usage, allowance, credits and Capuchin meters.
func (b *BillingService) Summary(ctx context.Context) (*BillingSummary, error) {
	org, err := b.c.org(ctx)
	if err != nil {
		return nil, err
	}
	var out BillingSummary
	return &out, b.c.do(ctx, http.MethodGet, b.c.apiURL+"/v1/billing-proxy/usage-summary?org_id="+org, nil, &out)
}

// Prices returns the public price list (no auth needed).
func (b *BillingService) Prices(ctx context.Context) ([]ModelPrice, error) {
	var out struct {
		Prices []ModelPrice `json:"prices"`
	}
	return out.Prices, b.c.doAuth(ctx, http.MethodGet, b.c.billingURL+"/v1/billing/prices", nil, &out, false)
}

// Buy starts a credit purchase of amountUSD ($10 to $2,000, whole cents).
func (s *CreditsService) Buy(ctx context.Context, amountUSD float64) (*CreditPurchase, error) {
	cents := int(amountUSD*100 + 0.5)
	if cents < 1000 || cents > 200000 {
		return nil, fmt.Errorf("aotus: credit amount must be $10 to $2,000, got $%.2f", amountUSD)
	}
	org, err := s.c.org(ctx)
	if err != nil {
		return nil, err
	}
	orgID, _ := strconv.ParseInt(org, 10, 64)
	var out CreditPurchase
	body := map[string]any{"org_id": orgID, "amount_cents": cents}
	return &out, s.c.do(ctx, http.MethodPost, s.c.apiURL+"/v1/credits/checkout", body, &out)
}

// Get returns the auto-reload settings.
func (a *AutoReloadService) Get(ctx context.Context) (*AutoReloadSettings, error) {
	org, err := a.c.org(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Settings               *AutoReloadSettings `json:"settings"`
		ReloadedThisMonthCents int                 `json:"reloaded_this_month_cents"`
	}
	if err := a.c.do(ctx, http.MethodGet, a.c.apiURL+"/v1/billing-proxy/auto-reload?org_id="+org, nil, &out); err != nil {
		return nil, err
	}
	if out.Settings == nil {
		out.Settings = &AutoReloadSettings{}
	}
	out.Settings.ReloadedThisMonthCents = out.ReloadedThisMonthCents
	return out.Settings, nil
}

// Set saves the auto-reload settings. On a team, only owners and admins may.
func (a *AutoReloadService) Set(ctx context.Context, s AutoReloadSettings) (*AutoReloadSettings, error) {
	org, err := a.c.org(ctx)
	if err != nil {
		return nil, err
	}
	orgID, _ := strconv.ParseInt(org, 10, 64)
	body := map[string]any{"org_id": orgID, "enabled": s.Enabled, "threshold_cents": s.ThresholdCents, "amount_cents": s.AmountCents, "monthly_limit_cents": s.MonthlyLimitCents}
	var out struct {
		Settings *AutoReloadSettings `json:"settings"`
	}
	if err := a.c.do(ctx, http.MethodPut, a.c.apiURL+"/v1/billing-proxy/auto-reload", body, &out); err != nil {
		return nil, err
	}
	if out.Settings == nil {
		return &s, nil
	}
	return out.Settings, nil
}

// List returns what paid for each model's requests over a period: "24h",
// "7d", "30d", "90d", or "" for the current billing cycle.
func (u *UsageService) List(ctx context.Context, since string) (*UsageReport, error) {
	switch since {
	case "", "24h", "7d", "30d", "90d":
	default:
		return nil, fmt.Errorf("aotus: usage period must be 24h, 7d, 30d, 90d or empty (billing cycle), got %q", since)
	}
	org, err := u.c.org(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{"org_id": {org}}
	if since != "" {
		q.Set("period", since)
	}
	var out UsageReport
	return &out, u.c.do(ctx, http.MethodGet, u.c.apiURL+"/v1/billing-proxy/usage-sources?"+q.Encode(), nil, &out)
}

// apiCaller is the shared HTTP half of the billing and usage services.
type apiCaller struct {
	token      string
	apiURL     string
	billingURL string
	http       *http.Client

	mu    sync.Mutex
	orgID string
}

// org is the organization the calls act on.
func (a *apiCaller) org(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.orgID != "" {
		return a.orgID, nil
	}
	var me struct {
		Orgs []struct {
			ID     int64 `json:"id"`
			IsPaid bool  `json:"is_paid"`
		} `json:"orgs"`
	}
	if err := a.do(ctx, http.MethodGet, a.apiURL+"/v1/me", nil, &me); err != nil {
		return "", err
	}
	if len(me.Orgs) == 0 {
		return "", fmt.Errorf("aotus: no organization yet; choose a plan at https://aotus.ai/pricing")
	}
	id := me.Orgs[0].ID
	for _, o := range me.Orgs {
		if o.IsPaid {
			id = o.ID
			break
		}
	}
	a.orgID = strconv.FormatInt(id, 10)
	return a.orgID, nil
}

func (a *apiCaller) do(ctx context.Context, method, u string, body, out any) error {
	return a.doAuth(ctx, method, u, body, out, true)
}

func (a *apiCaller) doAuth(ctx context.Context, method, u string, body, out any, auth bool) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if auth {
		if a.token == "" {
			return fmt.Errorf("aotus: no access token (set Options.AccessToken or AOTUS_ACCESS_TOKEN)")
		}
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Aotus-Client", "aotus-go/"+strings.TrimPrefix(Version, "v"))
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(resp, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("aotus: decode %s: %w", u, err)
	}
	return nil
}
