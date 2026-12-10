package main

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCommandCodeWindows(t *testing.T) {
	t.Run("fiveHour weekly and monthly credits", func(t *testing.T) {
		var resp commandCodeCreditsResponse
		resp.WindowLimits.FiveHour = &commandCodeWindow{
			Used:     3.5,
			Cap:      14,
			Exceeded: false,
			ResetAt:  float64(1796905135196),
		}
		resp.WindowLimits.Weekly = &commandCodeWindow{
			Used:     10,
			Cap:      35,
			Exceeded: true,
			ResetAt:  float64(1797491935196),
		}
		resp.Credits = &commandCodeCredits{
			MonthlyCredits:   69.99998215,
			PurchasedCredits: 0,
			FreeCredits:      0,
		}

		got := commandCodeWindows(resp)
		if len(got) != 3 {
			t.Fatalf("len(windows) = %d, want 3: %+v", len(got), got)
		}
		if got[0].Label != "5小时" || math.Abs(got[0].UsedPercent-25) > 1e-6 {
			t.Fatalf("fiveHour = %+v", got[0])
		}
		if !got[0].ResetAt.Equal(time.UnixMilli(1796905135196)) {
			t.Fatalf("fiveHour ResetAt = %v, want %v", got[0].ResetAt, time.UnixMilli(1796905135196))
		}
		if got[0].Used != 0 || got[0].Total != 0 {
			t.Fatalf("fiveHour should not set Used/Total: %+v", got[0])
		}

		if got[1].Label != "本周" || got[1].UsedPercent != 100 {
			t.Fatalf("weekly = %+v, want UsedPercent=100 when exceeded=true", got[1])
		}
		if !got[1].ResetAt.Equal(time.UnixMilli(1797491935196)) {
			t.Fatalf("weekly ResetAt = %v, want %v", got[1].ResetAt, time.UnixMilli(1797491935196))
		}

		if got[2].Label != "本月" || got[2].UsedPercent != -1 || got[2].Note != "剩余 $70.00" {
			t.Fatalf("monthly = %+v", got[2])
		}
	})

	t.Run("clamp and purchased credits and skip invalid windows", func(t *testing.T) {
		var resp commandCodeCreditsResponse
		resp.WindowLimits.FiveHour = &commandCodeWindow{
			Used:     -5,
			Cap:      10,
			Exceeded: false,
		}
		resp.WindowLimits.Weekly = &commandCodeWindow{
			Used:     0,
			Cap:      0,
			Exceeded: false,
		}
		resp.Credits = &commandCodeCredits{
			MonthlyCredits:   -1.2,
			PurchasedCredits: 12.5,
		}

		got := commandCodeWindows(resp)
		if len(got) != 2 {
			t.Fatalf("len(windows) = %d, want 2: %+v", len(got), got)
		}
		if got[0].Label != "5小时" || got[0].UsedPercent != 0 {
			t.Fatalf("fiveHour clamp = %+v", got[0])
		}
		if got[1].Label != "本月" || got[1].UsedPercent != -1 || got[1].Note != "剩余 $0.00（含充值 $12.50）" {
			t.Fatalf("monthly with purchased = %+v", got[1])
		}
	})

	t.Run("over 100 percent clamped", func(t *testing.T) {
		var resp commandCodeCreditsResponse
		resp.WindowLimits.FiveHour = &commandCodeWindow{
			Used:     20,
			Cap:      14,
			Exceeded: false,
		}
		got := commandCodeWindows(resp)
		if len(got) != 1 || got[0].UsedPercent != 100 {
			t.Fatalf("windows = %+v", got)
		}
	})
}

func TestProbeCommandCode(t *testing.T) {
	t.Run("default plan GOAT and hierarchy", func(t *testing.T) {
		var auth, ua string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth = r.Header.Get("Authorization")
			ua = r.Header.Get("user-agent")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"credits": {
					"belowThreshold": false,
					"creditThreshold": 0,
					"monthlyCredits": 69.99998215,
					"purchasedCredits": 0,
					"freeCredits": 0
				},
				"windowLimits": {
					"limited": true,
					"exceeded": null,
					"fiveHour": { "used": 7, "cap": 14, "exceeded": false, "resetAt": 1796905135196 },
					"weekly":   { "used": 35, "cap": 35, "exceeded": true,  "resetAt": 1797491935196 }
				}
			}`))
		}))
		defer srv.Close()

		oldURL := commandCodeCreditsURL
		oldKey := lookupCommandCodeAPIKey
		t.Cleanup(func() {
			commandCodeCreditsURL = oldURL
			lookupCommandCodeAPIKey = oldKey
		})
		commandCodeCreditsURL = srv.URL
		lookupCommandCodeAPIKey = func() (string, error) { return "test-cc-key", nil }

		got := probeCommandCode(context.Background())
		if got.Err != nil {
			t.Fatalf("unexpected err: %v", got.Err)
		}
		if auth != "Bearer test-cc-key" {
			t.Fatalf("Authorization = %q, want %q", auth, "Bearer test-cc-key")
		}
		if ua != "quota-dashboard" {
			t.Fatalf("user-agent = %q, want %q", ua, "quota-dashboard")
		}
		if got.Name != "Command Code" || got.Plan != "GOAT" {
			t.Fatalf("name/plan = %q / %q", got.Name, got.Plan)
		}
		if len(got.Windows) != 3 {
			t.Fatalf("windows = %+v", got.Windows)
		}
		if got.Windows[0].Label != "5小时" || math.Abs(got.Windows[0].UsedPercent-50) > 1e-6 || !got.Windows[0].ResetAt.Equal(time.UnixMilli(1796905135196)) {
			t.Fatalf("5小时 window = %+v", got.Windows[0])
		}
		if got.Windows[1].Label != "本周" || got.Windows[1].UsedPercent != 100 || !got.Windows[1].ResetAt.Equal(time.UnixMilli(1797491935196)) {
			t.Fatalf("本周 window = %+v", got.Windows[1])
		}
		if got.Windows[2].Label != "本月" || got.Windows[2].UsedPercent != -1 || got.Windows[2].Note != "剩余 $70.00" {
			t.Fatalf("本月 window = %+v", got.Windows[2])
		}

		applyQuotaHierarchy(&got)
		if got.Windows[0].UsedPercent != 100 || got.Windows[0].ConstrainedBy != "本周" {
			t.Fatalf("5小时应被本周额度盖住: %+v", got.Windows[0])
		}
		if got.Windows[2].UsedPercent != -1 || got.Windows[2].ConstrainedBy != "" {
			t.Fatalf("本月不应受层级覆盖影响: %+v", got.Windows[2])
		}
	})

	t.Run("prefer non-empty plan from response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"plan":"Pro","credits":{"monthlyCredits":20}}`))
		}))
		defer srv.Close()

		oldURL := commandCodeCreditsURL
		oldKey := lookupCommandCodeAPIKey
		t.Cleanup(func() {
			commandCodeCreditsURL = oldURL
			lookupCommandCodeAPIKey = oldKey
		})
		commandCodeCreditsURL = srv.URL
		lookupCommandCodeAPIKey = func() (string, error) { return "test-cc-key", nil }

		got := probeCommandCode(context.Background())
		if got.Err != nil {
			t.Fatalf("unexpected err: %v", got.Err)
		}
		if got.Plan != "Pro" {
			t.Fatalf("plan = %q, want Pro", got.Plan)
		}
	})
}

func TestProbeCommandCodeErrors(t *testing.T) {
	t.Run("missing env keys does not call http", func(t *testing.T) {
		called := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		t.Setenv("COMMANDCODE_API_KEY", "")
		t.Setenv("COMMAND_CODE_API_KEY", "")

		oldURL := commandCodeCreditsURL
		oldKey := lookupCommandCodeAPIKey
		t.Cleanup(func() {
			commandCodeCreditsURL = oldURL
			lookupCommandCodeAPIKey = oldKey
		})
		commandCodeCreditsURL = srv.URL
		lookupCommandCodeAPIKey = readCommandCodeAPIKey

		got := probeCommandCode(context.Background())
		if called {
			t.Fatal("未设置密钥时不应发起 HTTP 请求")
		}
		if got.Name != "Command Code" {
			t.Fatalf("Name = %q, want Command Code", got.Name)
		}
		if got.Err == nil || !strings.Contains(got.Err.Error(), "未设置 COMMANDCODE_API_KEY") {
			t.Fatalf("Err = %v, want contains 未设置 COMMANDCODE_API_KEY", got.Err)
		}
	})

	t.Run("http 401 does not leak secret", func(t *testing.T) {
		secret := "cc-secret-token-xyz-987654"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
		}))
		defer srv.Close()

		oldURL := commandCodeCreditsURL
		oldKey := lookupCommandCodeAPIKey
		t.Cleanup(func() {
			commandCodeCreditsURL = oldURL
			lookupCommandCodeAPIKey = oldKey
		})
		commandCodeCreditsURL = srv.URL
		lookupCommandCodeAPIKey = func() (string, error) { return secret, nil }

		got := probeCommandCode(context.Background())
		if got.Err == nil {
			t.Fatal("expected error for HTTP 401")
		}
		if !strings.Contains(got.Err.Error(), "HTTP 401") {
			t.Fatalf("Err = %v, want HTTP 401", got.Err)
		}
		if strings.Contains(got.Err.Error(), secret) {
			t.Fatalf("Err leaked secret: %v", got.Err)
		}
	})

	t.Run("empty json response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		oldURL := commandCodeCreditsURL
		oldKey := lookupCommandCodeAPIKey
		t.Cleanup(func() {
			commandCodeCreditsURL = oldURL
			lookupCommandCodeAPIKey = oldKey
		})
		commandCodeCreditsURL = srv.URL
		lookupCommandCodeAPIKey = func() (string, error) { return "test-cc-key", nil }

		got := probeCommandCode(context.Background())
		if got.Err == nil || got.Err.Error() != "响应中没有额度窗口" {
			t.Fatalf("Err = %v, want 响应中没有额度窗口", got.Err)
		}
	})

	t.Run("fallback env COMMAND_CODE_API_KEY", func(t *testing.T) {
		t.Setenv("COMMANDCODE_API_KEY", "   ")
		t.Setenv("COMMAND_CODE_API_KEY", "  fallback-key  ")
		got, err := readCommandCodeAPIKey()
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "fallback-key" {
			t.Fatalf("got %q, want fallback-key", got)
		}
	})
}

func TestResolveProvidersIncludesCommandCode(t *testing.T) {
	for _, spec := range []string{"commandcode", "COMMANDCODE"} {
		ps, err := resolveProviders(spec)
		if err != nil {
			t.Fatalf("resolveProviders(%q): %v", spec, err)
		}
		if len(ps) != 1 || ps[0].ID != "commandcode" || ps[0].Name != "Command Code" {
			t.Fatalf("resolveProviders(%q) = %+v", spec, ps)
		}
	}

	all, err := resolveProviders("all")
	if err != nil {
		t.Fatalf("resolveProviders(all): %v", err)
	}
	if !slicesContains(idsOf(all), "commandcode") {
		t.Fatalf("resolveProviders(all) does not include commandcode: %v", idsOf(all))
	}

	excluded, err := resolveProviders("all,-commandcode")
	if err != nil {
		t.Fatalf("resolveProviders(all,-commandcode): %v", err)
	}
	if slicesContains(idsOf(excluded), "commandcode") {
		t.Fatalf("resolveProviders(all,-commandcode) should exclude commandcode: %v", idsOf(excluded))
	}
}
