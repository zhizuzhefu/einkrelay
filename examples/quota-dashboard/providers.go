// Command quota-dashboard 汇总本机九家 AI 编程服务的额度使用情况，
// 渲染成一张适合电子墨水屏的灰度 PNG，并推送给 EInkRelay。
//
// 数据源（全部在本机实测可用）：
//
//	Claude      Keychain「Claude Code-credentials」→ api.anthropic.com/api/oauth/usage
//	Codex       ~/.codex/auth.json                → chatgpt.com/backend-api/wham/usage
//	Grok        ~/.grok/auth.json                 → cli-chat-proxy.grok.com/v1/billing?format=credits（周/月额度池）+ /v1/billing（月度 API credits）；套餐名回退 grok.com/rest/subscriptions
//	OpenCode Go OPENCODE_GO_API_KEY / OpenCode 凭据 → opencode.ai/inference/go/v1/usage
//	Command Code COMMANDCODE_API_KEY               → api.commandcode.ai/v1/billing/credits
//	Antigravity 本机 agy CLI 登录态                → agy usage --json（Gemini 模型池）
//	Kimi        环境变量 KIMI_API_KEY              → api.kimi.com/coding/v1/usages
//	GLM         环境变量 ZHIPUAI_API_KEY           → open.bigmodel.cn/api/monitor/usage/quota/limit
//
// MiniMax     环境变量 MINIMAX_API_KEY          → api.minimaxi.com/v1/api/openplatform/coding_plan/remains
//
//	DeepSeek    环境变量 DEEPSEEK_API_KEY          → api.deepseek.com/user/balance
//
// 展示哪几家由 -providers / DASHBOARD_PROVIDERS 配置，默认全部；
// 只有启用的来源才会被查询和展示，清单见 config.go。
//
// 用法：
//
//	DASHBOARD_FONT=/path/to/NotoSansCJKsc-Regular.otf \
//	EINKRELAY_HOST=192.168.15.244:8080 EINKRELAY_TOKEN=... \
//	go run .                # 查询九家额度 → 渲染 → 推送到 Kindle
//
//	go run . -o out.png                       # 只渲染到本地文件，不推送
//	go run . -providers claude,codex,glm      # 只查这三家，按此顺序展示
//	go run . -providers all,-grok             # 全部，但不查 Grok
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Window 是一个计费窗口的用量。
type Window struct {
	Label         string    // 「5小时」「本周」「本月」或模型族名
	UsedPercent   float64   // 0–100；-1 表示未知/不适用
	ResetAt       time.Time // 零值表示未知
	Note          string    // 非百分比信息（如账户余额），设置后替代百分比显示
	Used          float64   // 已用额度（绝对量）；<0 表示服务端不提供
	Total         float64   // 总额度（绝对量）；<=0 表示服务端不提供
	ConstrainedBy string    // 非空表示本窗口被更长周期的额度覆盖（值为该周期标签）
}

// ServiceUsage 是一家服务的查询结果。Err 非空时 Windows 无效。
type ServiceUsage struct {
	Name    string
	Plan    string
	Windows []Window
	Err     error
}

const httpTimeout = 15 * time.Second

func getJSON(ctx context.Context, url string, headers map[string]string, out any) error {
	return doJSON(ctx, http.MethodGet, url, headers, nil, out)
}

func postJSON(ctx context.Context, url string, headers map[string]string, body string, out any) error {
	return doJSON(ctx, http.MethodPost, url, headers, strings.NewReader(body), out)
}

func doJSON(ctx context.Context, method, url string, headers map[string]string, body io.Reader, out any) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			if seeker, ok := body.(io.Seeker); ok {
				seeker.Seek(0, io.SeekStart)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		lastErr = doJSONOnce(ctx, method, url, headers, body, out)
		if lastErr == nil {
			return nil
		}
		// HTTP 状态码错误（401/403/404…）重试无意义，只重试网络层错误
		var httpErr *httpStatusError
		if errors.As(lastErr, &httpErr) {
			return lastErr
		}
	}
	return lastErr
}

type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

func doJSONOnce(ctx context.Context, method, url string, headers map[string]string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Timeout: httpTimeout}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &httpStatusError{code: resp.StatusCode}
	}
	return json.Unmarshal(respBody, out)
}

func homePath(elem ...string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(append([]string{home}, elem...)...)
}

// parseResetTime 兼容 RFC3339 字符串与毫秒/秒级 Unix 时间戳。
func parseResetTime(v any) time.Time {
	switch t := v.(type) {
	case string:
		if ts, err := time.Parse(time.RFC3339Nano, t); err == nil {
			return ts
		}
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return epochToTime(n)
		}
	case float64:
		return epochToTime(int64(t))
	}
	return time.Time{}
}

func epochToTime(n int64) time.Time {
	if n > 1e12 { // 毫秒
		return time.UnixMilli(n)
	}
	if n > 1e9 { // 秒
		return time.Unix(n, 0)
	}
	return time.Time{}
}

// windowLabel 按窗口长度给一个中文标签。
func windowLabel(seconds int64) string {
	switch {
	case seconds <= 6*3600:
		return "5小时"
	case seconds <= 8*24*3600:
		return "本周"
	default:
		return "本月"
	}
}

// ─── Claude ───────────────────────────────────────────────────────────────

// claudeAccessToken 从 macOS Keychain 取 Claude Code 的 OAuth token；
// Linux 上回退到 ~/.claude/.credentials.json。
func claudeAccessToken() (string, error) {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("security", "find-generic-password", "-s", "Claude Code-credentials", "-w").Output()
		if err == nil {
			var creds struct {
				Oauth struct {
					AccessToken string `json:"accessToken"`
				} `json:"claudeAiOauth"`
			}
			if json.Unmarshal(out, &creds) == nil && creds.Oauth.AccessToken != "" {
				return creds.Oauth.AccessToken, nil
			}
		}
	}
	raw, err := os.ReadFile(homePath(".claude", ".credentials.json"))
	if err != nil {
		return "", errors.New("Keychain 与 ~/.claude/.credentials.json 均不可用")
	}
	var creds struct {
		Oauth struct {
			AccessToken string `json:"accessToken"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil || creds.Oauth.AccessToken == "" {
		return "", errors.New("无法解析 Claude 凭据")
	}
	return creds.Oauth.AccessToken, nil
}

func probeClaude(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "Claude"}
	token, err := claudeAccessToken()
	if err != nil {
		s.Err = err
		return s
	}
	var resp struct {
		FiveHour struct {
			Utilization float64 `json:"utilization"`
			ResetsAt    any     `json:"resets_at"`
		} `json:"five_hour"`
		SevenDay struct {
			Utilization float64 `json:"utilization"`
			ResetsAt    any     `json:"resets_at"`
		} `json:"seven_day"`
	}
	err = getJSON(ctx, "https://api.anthropic.com/api/oauth/usage", map[string]string{
		"Authorization":  "Bearer " + token,
		"anthropic-beta": "oauth-2025-04-20",
		"accept":         "application/json",
		"user-agent":     "quota-dashboard",
	}, &resp)
	if err != nil {
		s.Err = err
		return s
	}
	s.Plan = "subscription"
	s.Windows = []Window{
		{Label: "5小时", UsedPercent: resp.FiveHour.Utilization, ResetAt: parseResetTime(resp.FiveHour.ResetsAt)},
		{Label: "本周", UsedPercent: resp.SevenDay.Utilization, ResetAt: parseResetTime(resp.SevenDay.ResetsAt)},
	}
	return s
}

// ─── Codex ────────────────────────────────────────────────────────────────

type codexWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

func probeCodex(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "Codex"}
	raw, err := os.ReadFile(homePath(".codex", "auth.json"))
	if err != nil {
		s.Err = errors.New("~/.codex/auth.json 不可读")
		return s
	}
	var auth struct {
		Tokens struct {
			AccessToken string `json:"access_token"`
			AccountID   string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &auth); err != nil || auth.Tokens.AccessToken == "" {
		s.Err = errors.New("无法解析 Codex 凭据")
		return s
	}
	var resp struct {
		PlanType  string `json:"plan_type"`
		RateLimit struct {
			PrimaryWindow   *codexWindow `json:"primary_window"`
			SecondaryWindow *codexWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	err = getJSON(ctx, "https://chatgpt.com/backend-api/wham/usage", map[string]string{
		"Authorization":      "Bearer " + auth.Tokens.AccessToken,
		"ChatGPT-Account-Id": auth.Tokens.AccountID,
	}, &resp)
	if err != nil {
		s.Err = err
		return s
	}
	s.Plan = resp.PlanType
	for _, w := range []*codexWindow{resp.RateLimit.SecondaryWindow, resp.RateLimit.PrimaryWindow} {
		if w == nil {
			continue
		}
		s.Windows = append(s.Windows, Window{
			Label:       windowLabel(w.LimitWindowSeconds),
			UsedPercent: w.UsedPercent,
			ResetAt:     epochToTime(w.ResetAt),
		})
	}
	if len(s.Windows) == 0 {
		s.Err = errors.New("响应中没有限流窗口")
	}
	return s
}

// ─── Grok ─────────────────────────────────────────────────────────────────

// probeGrok 读取 Grok CLI 同源的 billing 接口。
//
// 注意：无 query 的 /v1/billing 只返回月度 API credits（monthlyLimit/used），
// 对 SuperGrok / X Premium+ 等统一计费用户并不是真正限制 Build 的额度。
// Grok CLI 的 /usage 用的是 ?format=credits，返回 currentPeriod
// （USAGE_PERIOD_TYPE_WEEKLY / MONTHLY）和可选的 creditUsagePercent。
// creditUsagePercent 是 proto3 标量：已用 0% 时字段会被省略，不是「未知」。
// subscriptionTier 现在经常也不在 billing 里，套餐名回退到 grok.com/rest/subscriptions。
func probeGrok(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "Grok"}
	raw, err := os.ReadFile(homePath(".grok", "auth.json"))
	if err != nil {
		s.Err = errors.New("~/.grok/auth.json 不可读")
		return s
	}
	var entries map[string]struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		s.Err = errors.New("无法解析 Grok 凭据")
		return s
	}
	var key string
	for id, e := range entries {
		if strings.HasPrefix(id, "https://auth.x.ai::") && e.Key != "" {
			key = e.Key
			break
		}
	}
	if key == "" {
		s.Err = errors.New("~/.grok/auth.json 中没有 auth.x.ai 凭据")
		return s
	}
	auth := map[string]string{"Authorization": "Bearer " + key}

	// 1) format=credits：CLI 同源的周/月额度池（统一计费用户以周为主）
	var credits struct {
		Config struct {
			CreditUsagePercent json.RawMessage `json:"creditUsagePercent"`
			CurrentPeriod      *struct {
				Type  string `json:"type"`
				Start string `json:"start"`
				End   string `json:"end"`
			} `json:"currentPeriod"`
			MonthlyLimit struct {
				Val float64 `json:"val"`
			} `json:"monthlyLimit"`
			Used struct {
				Val float64 `json:"val"`
			} `json:"used"`
			BillingPeriodEnd     string `json:"billingPeriodEnd"`
			IsUnifiedBillingUser bool   `json:"isUnifiedBillingUser"`
		} `json:"config"`
		SubscriptionTier      string `json:"subscriptionTier"`
		SubscriptionTierSnake string `json:"subscription_tier"`
	}
	if err := getJSON(ctx, "https://cli-chat-proxy.grok.com/v1/billing?format=credits", auth, &credits); err != nil {
		s.Err = err
		return s
	}
	s.Plan = prettyGrokTier(credits.SubscriptionTier)
	if s.Plan == "" {
		s.Plan = prettyGrokTier(credits.SubscriptionTierSnake)
	}

	if len(credits.Config.CreditUsagePercent) > 0 || credits.Config.CurrentPeriod != nil {
		label := "本周"
		resetAt := parseResetTime(credits.Config.BillingPeriodEnd)
		if p := credits.Config.CurrentPeriod; p != nil {
			switch {
			case strings.Contains(p.Type, "MONTHLY"):
				label = "本月"
			case strings.Contains(p.Type, "WEEKLY"):
				label = "本周"
			}
			if t := parseResetTime(p.End); !t.IsZero() {
				resetAt = t
			}
		} else if !credits.Config.IsUnifiedBillingUser {
			label = "本月"
		}
		s.Windows = append(s.Windows, Window{
			Label:       label,
			UsedPercent: grokUsagePercent(credits.Config.CreditUsagePercent),
			ResetAt:     resetAt,
		})
	}

	// 2) 月度 API credits：format=credits 若已带 monthlyLimit 则复用，否则再查裸端点
	monthLimit := credits.Config.MonthlyLimit.Val
	monthUsed := credits.Config.Used.Val
	monthEnd := credits.Config.BillingPeriodEnd
	if monthLimit <= 0 {
		var monthly struct {
			Config struct {
				MonthlyLimit struct {
					Val float64 `json:"val"`
				} `json:"monthlyLimit"`
				Used struct {
					Val float64 `json:"val"`
				} `json:"used"`
				BillingPeriodEnd string `json:"billingPeriodEnd"`
			} `json:"config"`
		}
		if err := getJSON(ctx, "https://cli-chat-proxy.grok.com/v1/billing", auth, &monthly); err == nil {
			monthLimit = monthly.Config.MonthlyLimit.Val
			monthUsed = monthly.Config.Used.Val
			monthEnd = monthly.Config.BillingPeriodEnd
		}
	}
	if monthLimit > 0 {
		pct := monthUsed / monthLimit * 100
		enriched := false
		for i := range s.Windows {
			if s.Windows[i].Label != "本月" {
				continue
			}
			// 同一「本月」行补上绝对量；百分比以额度池为准（若已有）
			s.Windows[i].Used = monthUsed
			s.Windows[i].Total = monthLimit
			if s.Windows[i].UsedPercent < 0 {
				s.Windows[i].UsedPercent = pct
			}
			if s.Windows[i].ResetAt.IsZero() {
				s.Windows[i].ResetAt = parseResetTime(monthEnd)
			}
			enriched = true
			break
		}
		if !enriched {
			s.Windows = append(s.Windows, Window{
				Label:       "本月",
				UsedPercent: pct,
				ResetAt:     parseResetTime(monthEnd),
				Used:        monthUsed,
				Total:       monthLimit,
			})
		}
		if s.Plan == "" {
			s.Plan = fmt.Sprintf("%.0f/%.0f credits", monthUsed, monthLimit)
		}
	}

	if s.Plan == "" {
		s.Plan = grokSubscriptionPlan(ctx, auth)
	}

	if len(s.Windows) == 0 {
		s.Err = errors.New("billing 响应中没有可用额度")
	}
	return s
}

// grokUsagePercent 把 billing 里的 creditUsagePercent 收成 0–100。
// proto3 标量 0 会被省略；也兼容 {val: N} 包装。
func grokUsagePercent(raw json.RawMessage) float64 {
	if len(raw) == 0 || string(raw) == "null" {
		return 0
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var wrap struct {
		Val float64 `json:"val"`
	}
	if json.Unmarshal(raw, &wrap) == nil {
		return wrap.Val
	}
	return 0
}

func prettyGrokTier(tier string) string {
	t := strings.TrimSpace(tier)
	t = strings.TrimPrefix(t, "SUBSCRIPTION_TIER_")
	if t == "" {
		return ""
	}
	switch strings.ToUpper(strings.ReplaceAll(t, " ", "_")) {
	case "X_PREMIUM_PLUS":
		return "X Premium+"
	case "X_PREMIUM":
		return "X Premium"
	case "SUPERGROK", "SUPER_GROK":
		return "SuperGrok"
	case "SUPERGROK_HEAVY", "SUPER_GROK_HEAVY":
		return "SuperGrok Heavy"
	default:
		return t
	}
}

// grokSubscriptionPlan 在 billing 没给套餐名时，从 grok.com 订阅接口补。
func grokSubscriptionPlan(ctx context.Context, auth map[string]string) string {
	var resp struct {
		Subscriptions []struct {
			Tier   string `json:"tier"`
			Status string `json:"status"`
		} `json:"subscriptions"`
	}
	if err := getJSON(ctx, "https://grok.com/rest/subscriptions", auth, &resp); err != nil {
		return ""
	}
	for _, sub := range resp.Subscriptions {
		if sub.Status != "" && !strings.Contains(sub.Status, "ACTIVE") {
			continue
		}
		if p := prettyGrokTier(sub.Tier); p != "" {
			return p
		}
	}
	return ""
}

// ─── OpenCode Go ──────────────────────────────────────────────────────────

// opencodeUsageURL 是 OpenCode Go 文档里的用量端点。rolling / weekly / monthly
// 分别对应 5 小时、本周、本月，percent 是已用百分比。
var opencodeUsageURL = "https://opencode.ai/inference/go/v1/usage"

// lookupOpenCodeAPIKey 便于测试替换；生产实现见 readOpenCodeAPIKey。
var lookupOpenCodeAPIKey = readOpenCodeAPIKey

type opencodeMeter struct {
	Status   string `json:"status"`
	Percent  float64
	ResetsAt string `json:"resetsAt"`
}

func (m *opencodeMeter) UnmarshalJSON(data []byte) error {
	var raw struct {
		Status   string          `json:"status"`
		Percent  json.RawMessage `json:"percent"`
		ResetsAt string          `json:"resetsAt"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Status = raw.Status
	m.ResetsAt = raw.ResetsAt
	m.Percent = -1
	if len(raw.Percent) == 0 || string(raw.Percent) == "null" {
		if raw.Status == "rate-limited" {
			m.Percent = 100
		}
		return nil
	}
	if err := json.Unmarshal(raw.Percent, &m.Percent); err != nil {
		return err
	}
	return nil
}

type opencodeUsageResponse struct {
	Plan  string `json:"plan"`
	Usage struct {
		Rolling *opencodeMeter `json:"rolling"`
		Weekly  *opencodeMeter `json:"weekly"`
		Monthly *opencodeMeter `json:"monthly"`
	} `json:"usage"`
}

// opencodeStored 是一条已保存的 OpenCode 凭据，来自 auth.json、sqlite 或
// `opencode auth export`。
type opencodeStored struct {
	IntegrationID string
	Active        bool
	Updated       int64
	Value         json.RawMessage
}

func probeOpenCode(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "OpenCode"}
	key, err := lookupOpenCodeAPIKey()
	if err != nil {
		s.Err = err
		return s
	}
	var resp opencodeUsageResponse
	if err := getJSON(ctx, opencodeUsageURL, map[string]string{
		"Authorization": "Bearer " + key,
		"user-agent":    "quota-dashboard",
	}, &resp); err != nil {
		s.Err = err
		return s
	}
	s.Plan = strings.TrimSpace(resp.Plan)
	if s.Plan == "" {
		s.Plan = "Go"
	}
	s.Windows = opencodeWindows(resp)
	if len(s.Windows) == 0 {
		s.Err = errors.New("响应中没有额度窗口")
	}
	return s
}

func opencodeWindows(resp opencodeUsageResponse) []Window {
	items := []struct {
		label string
		meter *opencodeMeter
	}{
		{"5小时", resp.Usage.Rolling},
		{"本周", resp.Usage.Weekly},
		{"本月", resp.Usage.Monthly},
	}
	var out []Window
	for _, item := range items {
		if item.meter == nil || item.meter.Percent < 0 {
			continue
		}
		out = append(out, Window{
			Label:       item.label,
			UsedPercent: item.meter.Percent,
			ResetAt:     parseResetTime(item.meter.ResetsAt),
		})
	}
	return out
}

// readOpenCodeAPIKey 按「显式环境变量 → OpenCode v2 凭据库 → auth.json」找
// Go 的 API key。v2 的 `opencode auth` 写 sqlite，auth.json 只兜旧版。
// opencode-go 优先于 Console 的 opencode，避免用错工作区的 key。
func readOpenCodeAPIKey() (string, error) {
	for _, env := range []string{"OPENCODE_GO_API_KEY", "OPENCODE_API_KEY"} {
		if k := strings.TrimSpace(os.Getenv(env)); k != "" {
			return k, nil
		}
	}
	if k, read := opencodeKeyFromDatabases(); read {
		if k != "" {
			return k, nil
		}
	} else if k := opencodeKeyFromCLI(); k != "" {
		return k, nil
	}
	for _, path := range opencodeAuthCandidates() {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if k := opencodeKeyFromAuthJSON(raw); k != "" {
			return k, nil
		}
	}
	return "", errors.New("未找到 OpenCode Go 凭据（设置 OPENCODE_GO_API_KEY，或在 OpenCode 里连接 OpenCode Go）")
}

func opencodeAuthCandidates() []string {
	var out []string
	if p := strings.TrimSpace(os.Getenv("OPENCODE_AUTH_JSON")); p != "" {
		out = append(out, p)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		out = append(out, filepath.Join(xdg, "opencode", "auth.json"))
	}
	if runtime.GOOS == "darwin" {
		out = append(out, homePath("Library", "Application Support", "opencode", "auth.json"))
	}
	out = append(out, homePath(".local", "share", "opencode", "auth.json"))
	return out
}

func opencodeDBCandidates() []string {
	var out []string
	if p := strings.TrimSpace(os.Getenv("OPENCODE_DB")); p != "" {
		out = append(out, p)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		out = append(out, filepath.Join(xdg, "opencode", "opencode.db"))
	}
	out = append(out, homePath(".local", "share", "opencode", "opencode.db"))
	return out
}

// opencodeKeyFromAuthJSON 解析 OpenCode v1 auth.json，以及 v2 曾用过的
// {accounts, active} 形状。认 type=api / type=key 的 key 字段。
func opencodeKeyFromAuthJSON(raw []byte) string {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	if accounts, ok := doc["accounts"]; ok {
		if k := opencodeKeyFromAccounts(accounts, doc["active"]); k != "" {
			return k
		}
	}
	var stored []opencodeStored
	for _, id := range []string{"opencode-go", "opencode"} {
		msg, ok := doc[id]
		if !ok {
			continue
		}
		stored = append(stored, opencodeStored{IntegrationID: id, Active: true, Value: msg})
	}
	return pickOpenCodeKey(stored)
}

func opencodeKeyFromAccounts(accountsRaw, activeRaw json.RawMessage) string {
	var accounts map[string]json.RawMessage
	if json.Unmarshal(accountsRaw, &accounts) != nil {
		return ""
	}
	var active map[string]string
	_ = json.Unmarshal(activeRaw, &active)
	var stored []opencodeStored
	for _, id := range []string{"opencode-go", "opencode"} {
		entry, ok := accounts[id]
		if !ok {
			continue
		}
		if opencodeKeyFromValue(entry) != "" {
			stored = append(stored, opencodeStored{IntegrationID: id, Active: true, Value: entry})
			continue
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(entry, &nested) != nil {
			continue
		}
		credIDs := make([]string, 0, len(nested))
		for credID := range nested {
			credIDs = append(credIDs, credID)
		}
		sort.Strings(credIDs)
		for _, credID := range credIDs {
			stored = append(stored, opencodeStored{
				IntegrationID: id,
				Active:        active[id] == "" || active[id] == credID,
				Value:         nested[credID],
			})
		}
	}
	return pickOpenCodeKey(stored)
}

func opencodeKeyFromValue(raw json.RawMessage) string {
	if len(bytesTrimSpace(raw)) == 0 || string(raw) == "null" {
		return ""
	}
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		asString = strings.TrimSpace(asString)
		if strings.HasPrefix(asString, "{") {
			return opencodeKeyFromValue(json.RawMessage(asString))
		}
		return asString
	}
	var obj struct {
		Type   string `json:"type"`
		Key    string `json:"key"`
		APIKey string `json:"apiKey"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	switch obj.Type {
	case "oauth", "external":
		return ""
	}
	if k := strings.TrimSpace(obj.Key); k != "" {
		return k
	}
	return strings.TrimSpace(obj.APIKey)
}

func pickOpenCodeKey(items []opencodeStored) string {
	rank := func(id string) int {
		switch id {
		case "opencode-go":
			return 0
		case "opencode":
			return 1
		default:
			return 2
		}
	}
	best := -1
	for i := range items {
		if opencodeKeyFromValue(items[i].Value) == "" || rank(items[i].IntegrationID) > 1 {
			continue
		}
		if best < 0 || opencodeStoredLess(items[i], items[best], rank) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return opencodeKeyFromValue(items[best].Value)
}

func opencodeStoredLess(a, b opencodeStored, rank func(string) int) bool {
	if ra, rb := rank(a.IntegrationID), rank(b.IntegrationID); ra != rb {
		return ra < rb
	}
	if a.Active != b.Active {
		return a.Active
	}
	return a.Updated > b.Updated
}

// opencodeKeyFromDatabases 读 OpenCode v2 的 credential 表。
// ok 为 false 表示一个库都没读成（没有 sqlite3、文件不存在或查询失败），
// 调用方再退到 CLI。读成了但没有 Go key 时 ok 为 true、key 为空。
func opencodeKeyFromDatabases() (string, bool) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		return "", false
	}
	sawDB := false
	for _, path := range opencodeDBCandidates() {
		if st, err := os.Stat(path); err != nil || st.IsDir() {
			continue
		}
		key, ok := opencodeKeyFromDB(sqlite3, path)
		if !ok {
			continue
		}
		sawDB = true
		if key != "" {
			return key, true
		}
	}
	return "", sawDB
}

func opencodeKeyFromDB(sqlite3, path string) (string, bool) {
	// 列名全部写成别名。sqlite3 -json 用结果列名做键，表达式当列名时不稳定。
	query := `SELECT integration_id AS integration_id,
COALESCE(active, 0) AS active,
time_updated AS updated,
value AS value
FROM credential
WHERE integration_id IN ('opencode-go', 'opencode')`
	cmd := exec.Command(sqlite3, "-json", path, query)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	if len(bytesTrimSpace(out)) == 0 {
		return "", true
	}
	var rows []struct {
		IntegrationID string `json:"integration_id"`
		Active        int    `json:"active"`
		Updated       int64  `json:"updated"`
		Value         string `json:"value"`
	}
	if json.Unmarshal(out, &rows) != nil {
		return "", false
	}
	items := make([]opencodeStored, 0, len(rows))
	for _, row := range rows {
		items = append(items, opencodeStored{
			IntegrationID: row.IntegrationID,
			Active:        row.Active != 0,
			Updated:       row.Updated,
			Value:         json.RawMessage(row.Value),
		})
	}
	return pickOpenCodeKey(items), true
}

func opencodeKeyFromCLI() string {
	bin, err := exec.LookPath("opencode")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var items []opencodeStored
	for _, id := range []string{"opencode-go", "opencode"} {
		cmd := exec.CommandContext(ctx, bin, "auth", "export", id)
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		var rows []struct {
			IntegrationID string          `json:"integrationID"`
			Active        bool            `json:"active"`
			Value         json.RawMessage `json:"value"`
		}
		if json.Unmarshal(out, &rows) != nil {
			continue
		}
		for _, row := range rows {
			integration := row.IntegrationID
			if integration == "" {
				integration = id
			}
			items = append(items, opencodeStored{
				IntegrationID: integration,
				Active:        row.Active,
				Value:         row.Value,
			})
		}
	}
	return pickOpenCodeKey(items)
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// ─── Command Code GOAT ────────────────────────────────────────────────────

var commandCodeCreditsURL = "https://api.commandcode.ai/v1/billing/credits"

// lookupCommandCodeAPIKey 便于测试替换；生产实现见 readCommandCodeAPIKey。
var lookupCommandCodeAPIKey = readCommandCodeAPIKey

type commandCodeWindow struct {
	Used     float64 `json:"used"`
	Cap      float64 `json:"cap"`
	Exceeded bool    `json:"exceeded"`
	ResetAt  any     `json:"resetAt"`
}

type commandCodeCredits struct {
	MonthlyCredits   float64 `json:"monthlyCredits"`
	PurchasedCredits float64 `json:"purchasedCredits"`
	FreeCredits      float64 `json:"freeCredits"`
}

type commandCodeCreditsResponse struct {
	Plan         string              `json:"plan"`
	Credits      *commandCodeCredits `json:"credits"`
	WindowLimits struct {
		FiveHour *commandCodeWindow `json:"fiveHour"`
		Weekly   *commandCodeWindow `json:"weekly"`
	} `json:"windowLimits"`
}

func readCommandCodeAPIKey() (string, error) {
	for _, env := range []string{"COMMANDCODE_API_KEY", "COMMAND_CODE_API_KEY"} {
		if k := strings.TrimSpace(os.Getenv(env)); k != "" {
			return k, nil
		}
	}
	return "", errors.New("未设置 COMMANDCODE_API_KEY")
}

func commandCodeWindows(resp commandCodeCreditsResponse) []Window {
	items := []struct {
		label string
		win   *commandCodeWindow
	}{
		{"5小时", resp.WindowLimits.FiveHour},
		{"本周", resp.WindowLimits.Weekly},
	}
	var out []Window
	for _, item := range items {
		if item.win == nil {
			continue
		}
		var pct float64
		switch {
		case item.win.Exceeded:
			pct = 100
		case item.win.Cap > 0:
			pct = item.win.Used / item.win.Cap * 100
			if pct < 0 {
				pct = 0
			} else if pct > 100 {
				pct = 100
			}
		default:
			continue
		}
		out = append(out, Window{
			Label:       item.label,
			UsedPercent: pct,
			ResetAt:     parseResetTime(item.win.ResetAt),
		})
	}
	if resp.Credits != nil {
		monthly := resp.Credits.MonthlyCredits
		if monthly < 0 {
			monthly = 0
		}
		note := fmt.Sprintf("剩余 $%.2f", monthly)
		if resp.Credits.PurchasedCredits > 0 {
			note = fmt.Sprintf("剩余 $%.2f（含充值 $%.2f）", monthly, resp.Credits.PurchasedCredits)
		}
		out = append(out, Window{
			Label:       "本月",
			UsedPercent: -1,
			Note:        note,
		})
	}
	return out
}

func probeCommandCode(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "Command Code"}
	key, err := lookupCommandCodeAPIKey()
	if err != nil {
		s.Err = err
		return s
	}
	var resp commandCodeCreditsResponse
	if err := getJSON(ctx, commandCodeCreditsURL, map[string]string{
		"Authorization": "Bearer " + key,
		"user-agent":    "quota-dashboard",
	}, &resp); err != nil {
		s.Err = err
		return s
	}
	s.Plan = strings.TrimSpace(resp.Plan)
	if s.Plan == "" {
		s.Plan = "GOAT"
	}
	s.Windows = commandCodeWindows(resp)
	if len(s.Windows) == 0 {
		s.Err = errors.New("响应中没有额度窗口")
	}
	return s
}

// ─── Antigravity (agy) ────────────────────────────────────────────────────

const agyAttemptTimeout = 35 * time.Second

var (
	// runAgyUsage 便于单测替换；生产实现见 execAgyUsage。
	runAgyUsage   = execAgyUsage
	agyRetryDelay = time.Second
	ansiEscapeRe  = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
)

type agyBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         any     `json:"reset_time"`
	Disabled          bool    `json:"disabled"`
}

type agyGroup struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Buckets []agyBucket `json:"buckets"`
}

type agyUsageResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Error   string `json:"error"`
	Command struct {
		Data struct {
			Groups []agyGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func findAgyBinary() (string, error) {
	if bin, err := exec.LookPath("agy"); err == nil {
		return bin, nil
	}
	if candidate := homePath(".local", "bin", "agy"); candidate != "" {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New("未找到 agy CLI（请安装 agy 或确认其在 PATH / ~/.local/bin/agy 可执行）")
}

func summarizeAgyStderr(stderr []byte) string {
	clean := ansiEscapeRe.ReplaceAllString(string(stderr), "")
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	var parts []string
	for _, line := range strings.Split(clean, "\n") {
		// 同一行里的 \r 通常是 spinner 覆盖帧，只保留最后一帧非空文本。
		last := ""
		for _, seg := range strings.Split(line, "\r") {
			if t := strings.TrimSpace(seg); t != "" {
				last = t
			}
		}
		if last != "" {
			parts = append(parts, last)
		}
	}
	summary := strings.Join(parts, "; ")
	runes := []rune(summary)
	if len(runes) > 160 {
		return string(runes[:160]) + "..."
	}
	return summary
}

func formatAgyExecError(err error, attemptTimedOut bool) error {
	if attemptTimedOut {
		return fmt.Errorf("agy usage 执行超时（%s）", agyAttemptTimeout)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if summary := summarizeAgyStderr(exitErr.Stderr); summary != "" {
			return fmt.Errorf("agy usage 失败: %s", summary)
		}
		return fmt.Errorf("agy usage 退出异常: %v", err)
	}
	return fmt.Errorf("agy usage 执行失败: %w", err)
}

func isRetryableAgyExecError(rawErr, formattedErr error) bool {
	if errors.Is(rawErr, exec.ErrNotFound) || errors.Is(rawErr, os.ErrNotExist) || errors.Is(rawErr, os.ErrPermission) {
		return false
	}
	msg := strings.ToLower(formattedErr.Error())
	for _, phrase := range []string{
		"not signed in",
		"not authenticated",
		"unauthenticated",
		"not logged in",
		"login required",
		"authentication required",
		"waiting for authentication",
		"未登录",
	} {
		if strings.Contains(msg, phrase) {
			return false
		}
	}
	return true
}

func execAgyUsage(ctx context.Context) ([]byte, error) {
	bin, err := findAgyBinary()
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(agyRetryDelay):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, agyAttemptTimeout)
		out, err := exec.CommandContext(attemptCtx, bin, "usage", "--json").Output()
		attemptTimedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("agy usage 已取消: %w", ctx.Err())
		}
		lastErr = formatAgyExecError(err, attemptTimedOut)
		if !isRetryableAgyExecError(err, lastErr) {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func agyWindowLabel(window, id string) string {
	w := strings.ToLower(strings.TrimSpace(window))
	switch w {
	case "5h":
		return "5小时"
	case "weekly":
		return "本周"
	case "monthly":
		return "本月"
	}
	if w != "" {
		return ""
	}
	lid := strings.ToLower(strings.TrimSpace(id))
	switch {
	case strings.Contains(lid, "5h"):
		return "5小时"
	case strings.Contains(lid, "weekly"):
		return "本周"
	case strings.Contains(lid, "monthly"):
		return "本月"
	}
	return ""
}

func agyWindowOrder(label string) int {
	switch label {
	case "5小时":
		return 0
	case "本周":
		return 1
	case "本月":
		return 2
	default:
		return 3
	}
}

func agyUsedPercent(remaining float64) float64 {
	if math.IsNaN(remaining) || math.IsInf(remaining, -1) {
		return 100
	}
	if math.IsInf(remaining, 1) {
		return 0
	}
	used := (1 - remaining) * 100
	if used < 0 {
		return 0
	}
	if used > 100 {
		return 100
	}
	return used
}

func agyGroupWindows(g agyGroup) []Window {
	var windows []Window
	for _, b := range g.Buckets {
		label := agyWindowLabel(b.Window, b.ID)
		if label == "" {
			continue
		}
		resetAt := parseResetTime(b.ResetTime)
		// proto3 Timestamp 零值常表现为 1970-01-01T00:00:00Z；Go 中 IsZero() 为 false，
		// 若不归零会导致 render.go 误判为过去时间而输出「即将重置」。
		if !resetAt.IsZero() && resetAt.Unix() <= 0 {
			resetAt = time.Time{}
		}
		windows = append(windows, Window{
			Label:       label,
			UsedPercent: agyUsedPercent(b.RemainingFraction),
			ResetAt:     resetAt,
		})
	}
	return windows
}

func parseAgyUsage(raw []byte) ([]Window, error) {
	var resp agyUsageResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("解析 agy 输出失败: %w", err)
	}
	if resp.Status != "" && resp.Status != "SUCCESS" {
		detail := strings.TrimSpace(resp.Error)
		if detail == "" {
			detail = strings.TrimSpace(resp.Message)
		}
		if detail != "" {
			return nil, fmt.Errorf("agy 返回状态 %s: %s", resp.Status, detail)
		}
		return nil, fmt.Errorf("agy 返回状态 %s", resp.Status)
	}

	var chosen []Window
	for _, g := range resp.Command.Data.Groups {
		if len(g.Buckets) == 0 || !strings.Contains(strings.ToLower(g.Name), "gemini") {
			continue
		}
		if ws := agyGroupWindows(g); len(ws) > 0 {
			chosen = ws
			break
		}
	}
	if len(chosen) == 0 {
		for _, g := range resp.Command.Data.Groups {
			if len(g.Buckets) == 0 {
				continue
			}
			if ws := agyGroupWindows(g); len(ws) > 0 {
				chosen = ws
				break
			}
		}
	}
	if len(chosen) == 0 {
		return nil, errors.New("agy 响应中没有有效额度窗口")
	}

	sort.SliceStable(chosen, func(i, j int) bool {
		return agyWindowOrder(chosen[i].Label) < agyWindowOrder(chosen[j].Label)
	})
	return chosen, nil
}

func probeAgy(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "Antigravity"}
	raw, err := runAgyUsage(ctx)
	if err != nil {
		s.Err = err
		return s
	}
	windows, err := parseAgyUsage(raw)
	if err != nil {
		s.Err = err
		return s
	}
	s.Windows = windows
	return s
}

// ─── Kimi ─────────────────────────────────────────────────────────────────

func probeKimi(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "Kimi"}
	apiKey := os.Getenv("KIMI_API_KEY")
	if apiKey == "" {
		s.Err = errors.New("未设置 KIMI_API_KEY")
		return s
	}
	var resp struct {
		User struct {
			Membership struct {
				Level string `json:"level"`
			} `json:"membership"`
		} `json:"user"`
		Usage struct {
			Limit     string `json:"limit"`
			Used      string `json:"used"`
			ResetTime any    `json:"resetTime"`
		} `json:"usage"`
		Limits []struct {
			Detail struct {
				Limit     string `json:"limit"`
				Used      string `json:"used"`
				ResetTime any    `json:"resetTime"`
			} `json:"detail"`
		} `json:"limits"`
	}
	err := getJSON(ctx, "https://api.kimi.com/coding/v1/usages", map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, &resp)
	if err != nil {
		s.Err = err
		return s
	}
	s.Plan = strings.TrimPrefix(resp.User.Membership.Level, "LEVEL_")
	num := func(s string) float64 {
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
	pct := func(limit, used string) float64 {
		l, u := num(limit), num(used)
		if l <= 0 {
			return -1
		}
		return u / l * 100
	}
	for _, item := range resp.Limits {
		s.Windows = append(s.Windows, Window{
			Label:       "5小时",
			UsedPercent: pct(item.Detail.Limit, item.Detail.Used),
			ResetAt:     parseResetTime(item.Detail.ResetTime),
			Used:        num(item.Detail.Used),
			Total:       num(item.Detail.Limit),
		})
	}
	s.Windows = append(s.Windows, Window{
		Label:       "本周",
		UsedPercent: pct(resp.Usage.Limit, resp.Usage.Used),
		ResetAt:     parseResetTime(resp.Usage.ResetTime),
		Used:        num(resp.Usage.Used),
		Total:       num(resp.Usage.Limit),
	})
	return s
}

// ─── GLM（智谱）────────────────────────────────────────────────────────────

func probeGLM(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "GLM"}
	key := os.Getenv("ZHIPUAI_API_KEY")
	if key == "" {
		key = os.Getenv("GLM_API_KEY")
	}
	if key == "" {
		s.Err = errors.New("未设置 ZHIPUAI_API_KEY")
		return s
	}
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Level  string `json:"level"`
			Limits []struct {
				Type          string  `json:"type"`
				Unit          int     `json:"unit"`
				Usage         float64 `json:"usage"`        // 额度总量（字段名 misleading，实测如此）
				CurrentValue  float64 `json:"currentValue"` // 已用量
				Percentage    float64 `json:"percentage"`
				NextResetTime int64   `json:"nextResetTime"`
			} `json:"limits"`
		} `json:"data"`
	}
	err := getJSON(ctx, "https://open.bigmodel.cn/api/monitor/usage/quota/limit", map[string]string{
		"Authorization": "Bearer " + key,
	}, &resp)
	if err != nil {
		s.Err = err
		return s
	}
	if !resp.Success {
		s.Err = errors.New("接口返回 success=false")
		return s
	}
	s.Plan = resp.Data.Level
	for _, item := range resp.Data.Limits {
		var label string
		switch item.Unit {
		case 3:
			label = "5小时"
		case 6:
			label = "本周"
		default:
			label = "本月"
		}
		if item.Type == "TIME_LIMIT" {
			continue // MCP 次数额度，不在面板展示
		}
		s.Windows = append(s.Windows, Window{
			Label:       label,
			UsedPercent: item.Percentage,
			ResetAt:     epochToTime(item.NextResetTime),
			Used:        item.CurrentValue,
			Total:       item.Usage,
		})
	}
	if len(s.Windows) == 0 {
		s.Err = errors.New("响应中没有额度窗口")
	}
	return s
}

// ─── MiniMax ──────────────────────────────────────────────────────────────

func probeMiniMax(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "MiniMax"}
	key := os.Getenv("MINIMAX_API_KEY")
	if key == "" {
		s.Err = errors.New("未设置 MINIMAX_API_KEY")
		return s
	}
	var resp struct {
		ModelRemains []struct {
			ModelName                       string  `json:"model_name"`
			CurrentIntervalRemainingPercent float64 `json:"current_interval_remaining_percent"`
			CurrentWeeklyRemainingPercent   float64 `json:"current_weekly_remaining_percent"`
			CurrentIntervalTotalCount       float64 `json:"current_interval_total_count"`
			CurrentIntervalUsageCount       float64 `json:"current_interval_usage_count"`
			CurrentWeeklyTotalCount         float64 `json:"current_weekly_total_count"`
			CurrentWeeklyUsageCount         float64 `json:"current_weekly_usage_count"`
			EndTime                         int64   `json:"end_time"`
			WeeklyEndTime                   int64   `json:"weekly_end_time"`
		} `json:"model_remains"`
	}
	err := getJSON(ctx, "https://api.minimaxi.com/v1/api/openplatform/coding_plan/remains", map[string]string{
		"Authorization": "Bearer " + key,
	}, &resp)
	if err != nil {
		s.Err = err
		return s
	}
	if len(resp.ModelRemains) == 0 {
		s.Err = errors.New("响应中没有 model_remains")
		return s
	}
	// Coding Plan 的额度在 general 模型上；找不到就用第一条。
	m := resp.ModelRemains[0]
	for _, item := range resp.ModelRemains {
		if item.ModelName == "general" {
			m = item
			break
		}
	}
	s.Plan = "coding plan"
	s.Windows = []Window{
		{
			Label:       "5小时",
			UsedPercent: 100 - m.CurrentIntervalRemainingPercent,
			ResetAt:     epochToTime(m.EndTime),
			Used:        m.CurrentIntervalUsageCount,
			Total:       m.CurrentIntervalTotalCount,
		},
		{
			Label:       "本周",
			UsedPercent: 100 - m.CurrentWeeklyRemainingPercent,
			ResetAt:     epochToTime(m.WeeklyEndTime),
			Used:        m.CurrentWeeklyUsageCount,
			Total:       m.CurrentWeeklyTotalCount,
		},
	}
	return s
}

// ─── DeepSeek ─────────────────────────────────────────────────────────────

// deepSeekBalanceFull 是按量余额换算百分比时的满额基准（元）。
// 余额 ≥ 此值视为可用 100% / 已用 0%；更低时按比例换算，例如
// 剩余 900 → 已用 10% · 可用 90%。面板不展示具体金额。
const deepSeekBalanceFull = 1000.0

func probeDeepSeek(ctx context.Context) ServiceUsage {
	s := ServiceUsage{Name: "DeepSeek"}
	key := os.Getenv("DEEPSEEK_API_KEY")
	if key == "" {
		s.Err = errors.New("未设置 DEEPSEEK_API_KEY")
		return s
	}
	var resp struct {
		BalanceInfos []struct {
			Currency     string `json:"currency"`
			TotalBalance string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	err := getJSON(ctx, "https://api.deepseek.com/user/balance", map[string]string{
		"Authorization": "Bearer " + key,
	}, &resp)
	if err != nil {
		s.Err = err
		return s
	}
	if len(resp.BalanceInfos) == 0 {
		s.Err = errors.New("响应中没有 balance_infos")
		return s
	}
	balance, err := strconv.ParseFloat(resp.BalanceInfos[0].TotalBalance, 64)
	if err != nil {
		s.Err = errors.New("无法解析余额")
		return s
	}
	if balance < 0 {
		balance = 0
	}
	s.Plan = "按量付费"
	// 按量账户没有窗口和重置：以 deepSeekBalanceFull 为满额基准做线性换算。
	// 进度条与其它服务一致按「已用」填充；文案同时给出已用/可用百分比。
	avail := balance
	if avail > deepSeekBalanceFull {
		avail = deepSeekBalanceFull
	}
	usedPct := (deepSeekBalanceFull - avail) / deepSeekBalanceFull * 100
	availPct := avail / deepSeekBalanceFull * 100
	s.Windows = []Window{{
		Label:       "余额",
		UsedPercent: usedPct,
		Note:        fmt.Sprintf("已用 %.0f%% · 可用 %.0f%%", usedPct, availPct),
	}}
	return s
}

// periodRank 给窗口排层级：短周期在前。无法识别的标签按 0 处理
// （同层之间不互相覆盖）。
func periodRank(label string) int {
	switch label {
	case "本周":
		return 1
	case "本月":
		return 2
	}
	return 0
}

// applyQuotaHierarchy 处理嵌套额度：5 小时 ⊂ 本周 ⊂ 本月。
// 各周期窗口相互独立，平时各自展示自身的已用百分比；只有当某个更长
// 周期已经用尽（100%）时，短周期才同样不可用——此时把短周期也显示为
// 100%，并记 ConstrainedBy 供界面标注限制来源。
func applyQuotaHierarchy(s *ServiceUsage) {
	for i := range s.Windows {
		wi := &s.Windows[i]
		if wi.UsedPercent < 0 {
			continue
		}
		ri := periodRank(wi.Label)
		for j := range s.Windows {
			wj := &s.Windows[j]
			if j == i || wj.UsedPercent < 0 || periodRank(wj.Label) <= ri {
				continue
			}
			if wj.UsedPercent >= 100 {
				wi.UsedPercent = 100
				wi.ConstrainedBy = wj.Label
			}
		}
	}
}

// ─── 汇总 ─────────────────────────────────────────────────────────────────

// probeAll 并发查询已启用的来源（见 config.go），返回结果的顺序与
// providers 一致——未启用的来源不查询，也不占面板位置。
func probeAll(ctx context.Context, providers []provider) []ServiceUsage {
	results := make([]ServiceUsage, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		wg.Add(1)
		go func(i int, p provider) {
			defer wg.Done()
			results[i] = p.Probe(ctx)
		}(i, p)
	}
	wg.Wait()
	for i := range results {
		applyQuotaHierarchy(&results[i])
	}
	return results
}
