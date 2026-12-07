package aotus

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type seen struct {
	method, path, auth, client string
	body                       map[string]any
}

// billingServer answers like api.aotus.ai and billing.aotus.ai together.
func billingServer(t *testing.T, routes map[string]string) (*httptest.Server, *[]seen) {
	t.Helper()
	var log []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := seen{method: r.Method, path: r.URL.RequestURI(), auth: r.Header.Get("Authorization"), client: r.Header.Get("X-Aotus-Client")}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			_ = json.Unmarshal(raw, &s.body)
		}
		log = append(log, s)
		body, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &log
}

func billingClient(srv *httptest.Server, org int64) *Client {
	return NewClient(Options{AccessToken: "jwt", APIKey: "aotus_live_x", OrgID: org, APIURL: srv.URL, BillingURL: srv.URL + "/"})
}

func TestBillingSummaryResolvesThePaidOrg(t *testing.T) {
	t.Setenv("AOTUS_ORG_ID", "")
	srv, log := billingServer(t, map[string]string{
		"GET /v1/me": `{"orgs":[{"id":3,"is_paid":false},{"id":7,"is_paid":true}]}`,
		"GET /v1/billing-proxy/usage-summary": `{"plan":"pro","allowance_micros":20000000,"allowance_left_micros":16800000,
			"credits_micros":25000000,"auto_reload":{"enabled":true,"threshold_cents":500,"amount_cents":2500,"monthly_limit_cents":null},
			"capuchin":{"pace":"steady","windows":{"week":{"used_percent":18,"reset_at":"2026-12-10T00:00:00Z"}}}}`,
	})
	c := billingClient(srv, 0)
	s, err := c.Billing.Summary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Plan != "pro" || s.AllowanceLeftMicros != 16_800_000 || s.CreditsMicros != 25_000_000 || s.AutoReload == nil || !s.AutoReload.Enabled || s.AutoReload.MonthlyLimitCents != nil {
		t.Fatalf("summary %+v", s)
	}
	if w := s.Capuchin.Windows["week"]; w.UsedPercent != 18 || s.Capuchin.Pace != "steady" {
		t.Fatalf("capuchin %+v", s.Capuchin)
	}
	if _, err := c.Billing.Summary(context.Background()); err != nil {
		t.Fatal(err)
	}
	l := *log
	if len(l) != 3 || l[0].path != "/v1/me" || l[1].path != "/v1/billing-proxy/usage-summary?org_id=7" || l[2].path != l[1].path {
		t.Fatalf("calls %+v (the org is looked up once)", l)
	}
	if l[1].auth != "Bearer jwt" || !strings.HasPrefix(l[1].client, "aotus-go/") {
		t.Fatalf("headers %+v", l[1])
	}
}

func TestBillingPricesArePublic(t *testing.T) {
	srv, log := billingServer(t, map[string]string{
		"GET /v1/billing/prices": `{"prices":[{"model":"capuchin-2","input_micros":300000,"output_micros":1200000,"cached_input_micros":30000}]}`,
	})
	p, err := billingClient(srv, 1).Billing.Prices(context.Background())
	if err != nil || len(p) != 1 || p[0].Model != "capuchin-2" || p[0].OutputMicros != 1_200_000 {
		t.Fatalf("prices %+v %v", p, err)
	}
	if (*log)[0].auth != "" {
		t.Fatal("prices sent a token")
	}
}

func TestCreditsBuy(t *testing.T) {
	srv, log := billingServer(t, map[string]string{
		"POST /v1/credits/checkout": `{"purchase_id":42,"status":"requires_payment_method","payment_intent_id":"pi_1","client_secret":"pi_1_secret"}`,
	})
	c := billingClient(srv, 9)
	p, err := c.Billing.Credits.Buy(context.Background(), 25)
	if err != nil || p.Status != "requires_payment_method" || p.ClientSecret != "pi_1_secret" {
		t.Fatalf("purchase %+v %v", p, err)
	}
	if b := (*log)[0].body; b["org_id"] != float64(9) || b["amount_cents"] != float64(2500) {
		t.Fatalf("body %v", b)
	}
	for _, bad := range []float64{5, 2500} {
		if _, err := c.Billing.Credits.Buy(context.Background(), bad); err == nil {
			t.Errorf("$%v accepted", bad)
		}
	}
	if len(*log) != 1 {
		t.Fatal("an out-of-range amount reached the server")
	}
}

func TestAutoReloadGetAndSet(t *testing.T) {
	srv, log := billingServer(t, map[string]string{
		"GET /v1/billing-proxy/auto-reload": `{"settings":{"enabled":false,"threshold_cents":500,"amount_cents":2500,"monthly_limit_cents":20000,"has_payment_method":true},"reloaded_this_month_cents":2500}`,
		"PUT /v1/billing-proxy/auto-reload": `{"settings":{"enabled":true,"threshold_cents":500,"amount_cents":2500,"monthly_limit_cents":20000}}`,
	})
	c := billingClient(srv, 4)
	g, err := c.Billing.AutoReload.Get(context.Background())
	if err != nil || g.Enabled || !g.HasPaymentMethod || g.ReloadedThisMonthCents != 2500 || *g.MonthlyLimitCents != 20000 {
		t.Fatalf("get %+v %v", g, err)
	}
	if (*log)[0].path != "/v1/billing-proxy/auto-reload?org_id=4" {
		t.Fatalf("path %s", (*log)[0].path)
	}
	limit := 20000
	s, err := c.Billing.AutoReload.Set(context.Background(), AutoReloadSettings{Enabled: true, ThresholdCents: 500, AmountCents: 2500, MonthlyLimitCents: &limit})
	if err != nil || !s.Enabled {
		t.Fatalf("set %+v %v", s, err)
	}
	if b := (*log)[1].body; b["org_id"] != float64(4) || b["enabled"] != true || b["monthly_limit_cents"] != float64(20000) {
		t.Fatalf("body %v", b)
	}
}

func TestUsageList(t *testing.T) {
	srv, log := billingServer(t, map[string]string{
		"GET /v1/billing-proxy/usage-sources": `{"from":"2026-11-30T00:00:00Z","to":"2026-12-07T00:00:00Z","models":[{"model":"capuchin-2","requests":40,"included_requests":38,"allowance_micros":120000}]}`,
	})
	c := billingClient(srv, 2)
	r, err := c.Usage.List(context.Background(), "7d")
	if err != nil || len(r.Models) != 1 || r.Models[0].IncludedRequests != 38 {
		t.Fatalf("usage %+v %v", r, err)
	}
	if (*log)[0].path != "/v1/billing-proxy/usage-sources?org_id=2&period=7d" {
		t.Fatalf("path %s", (*log)[0].path)
	}
	if _, err := c.Usage.List(context.Background(), ""); err != nil || (*log)[1].path != "/v1/billing-proxy/usage-sources?org_id=2" {
		t.Fatalf("billing cycle: %v %s", err, (*log)[1].path)
	}
	if _, err := c.Usage.List(context.Background(), "1y"); err == nil {
		t.Fatal("1y accepted")
	}
}

func TestBillingNeedsAToken(t *testing.T) {
	t.Setenv("AOTUS_ACCESS_TOKEN", "")
	t.Setenv("AOTUS_API_KEY", "")
	c := NewClient(Options{OrgID: 1, APIURL: "http://127.0.0.1:1"})
	if _, err := c.Billing.Summary(context.Background()); err == nil || !strings.Contains(err.Error(), "access token") {
		t.Fatalf("err %v", err)
	}
}

// What model-proxy (entitlement.go, meter.go) and the platform answer.
func TestAPIErrorMapping(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		check   func(t *testing.T, err error)
	}{
		{"balance exhausted", 402, map[string]string{"X-Aotus-Billing-Reason": "no_balance"},
			`{"error":{"type":"insufficient_balance","code":"balance_exhausted","reason":"no_balance","message":"You've used this month's model allowance","plan":"pro","upgrade_url":"/dashboard/billing?upgrade=1","add_credits_url":"/dashboard/billing?credits=1","plan_used_micros":20000000,"credits_micros":0}}`,
			func(t *testing.T, err error) {
				var e *InsufficientBalanceError
				if !errors.As(err, &e) || e.Code != "balance_exhausted" || e.NeedsPlan() || e.PlanUsedMicros != 20_000_000 || e.AddCreditsURL != "https://aotus.ai/dashboard/billing?credits=1" {
					t.Fatalf("%T %+v", err, e)
				}
			}},
		{"no plan", 402, nil,
			`{"error":{"type":"plan_required","code":"no_plan","reason":"no_plan","message":"Aotus needs an active plan."}}`,
			func(t *testing.T, err error) {
				var e *PlanRequiredError
				if !errors.As(err, &e) || e.Plan.Code != "no_plan" {
					t.Fatalf("%T %v", err, err)
				}
			}},
		{"team member cap", 402, map[string]string{"X-Aotus-Billing-Reason": "member_cap"},
			`{"error":{"type":"insufficient_balance","code":"balance_exhausted","reason":"member_cap","message":"You've reached the monthly limit your team set for you."}}`,
			func(t *testing.T, err error) {
				var e *SpendCapError
				if !errors.As(err, &e) || e.Reason != "member_cap" {
					t.Fatalf("%T %v", err, err)
				}
			}},
		{"capuchin window", 429, map[string]string{"Retry-After": "3600", "X-Aotus-Capuchin-Limit": "5h"},
			`{"error":{"type":"rate_limit","code":"capuchin_limit","window":"5h","message":"Capuchin 5-hour limit","reset_at":"2026-12-07T21:00:00Z","can_use_credits":true}}`,
			func(t *testing.T, err error) {
				var e *SpendCapError
				if !errors.As(err, &e) || e.Window != "5h" || !e.ResetAt.Equal(time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)) || e.RetryAfter != time.Hour || !e.CanUseCredits {
					t.Fatalf("%T %+v", err, e)
				}
				var api *APIError
				if !errors.As(err, &api) || api.Status != 429 {
					t.Fatal("does not unwrap to *APIError")
				}
			}},
		{"any 429 is a SpendCapError (as in the TS and Python SDKs)", 429, nil,
			`{"error":{"type":"rate_limit_error","code":"rate_limited","message":"Slow down"}}`,
			func(t *testing.T, err error) {
				var s *SpendCapError
				var api *APIError
				if !errors.As(err, &s) || !errors.As(err, &api) || api.Code != "rate_limited" {
					t.Fatalf("%T %v", err, err)
				}
			}},
		{"feature needs a plan", 403, nil,
			`{"error":{"type":"plan_required","code":"plan_required","message":"Design needs Pro","upgrade_url":"/pricing"}}`,
			func(t *testing.T, err error) {
				var e *PlanRequiredError
				if !errors.As(err, &e) || e.UpgradeURL() != "https://aotus.ai/pricing" || !strings.Contains(err.Error(), "Design needs Pro") {
					t.Fatalf("%T %v", err, err)
				}
				var api *APIError
				if !errors.As(err, &api) || api.Status != 403 {
					t.Fatal("does not unwrap to *APIError")
				}
			}},
		{"region", 403, nil,
			`{"error":{"type":"permission_error","code":"region_unavailable","message":"Aotus is not available in your region."}}`,
			func(t *testing.T, err error) {
				var p *PlanRequiredError
				var api *APIError
				if errors.As(err, &p) || !errors.As(err, &api) || api.Code != "region_unavailable" {
					t.Fatalf("%T %v", err, err)
				}
			}},
		{"platform string error", 403, nil, `{"error":"Not a member of this organization"}`,
			func(t *testing.T, err error) {
				var api *APIError
				if !errors.As(err, &api) || api.Message != "Not a member of this organization" {
					t.Fatalf("%T %v", err, err)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range c.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			_, err := billingClient(srv, 1).Billing.Summary(context.Background())
			c.check(t, err)
		})
	}
}

// A refused completion surfaces the same typed error on the stream.
func TestStreamMapsBillingErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"type":"insufficient_balance","code":"balance_exhausted","message":"no credits"}}`)
	}))
	defer srv.Close()
	c := NewClient(Options{APIKey: "k", ProxyURL: srv.URL})
	for ev := range c.Stream(context.Background(), "hi") {
		if ev.Type == EventError {
			var e *InsufficientBalanceError
			if !errors.As(ev.Err, &e) {
				t.Fatalf("%T %v", ev.Err, ev.Err)
			}
			return
		}
	}
	t.Fatal("no error event")
}
