package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveProvidersIncludesAgy(t *testing.T) {
	ps, err := resolveProviders("agy")
	if err != nil {
		t.Fatalf("resolveProviders(\"agy\") 失败: %v", err)
	}
	if len(ps) != 1 || ps[0].ID != "agy" || ps[0].Name != "Antigravity" {
		t.Fatalf("providers = %+v", ps)
	}

	psUpper, err := resolveProviders("AGY")
	if err != nil {
		t.Fatalf("resolveProviders(\"AGY\") 失败: %v", err)
	}
	if len(psUpper) != 1 || psUpper[0].ID != "agy" || psUpper[0].Name != "Antigravity" {
		t.Fatalf("case-insensitive providers = %+v", psUpper)
	}

	five, err := resolveProviders("claude,codex,grok,opencode,agy")
	if err != nil {
		t.Fatalf("resolveProviders 5 家失败: %v", err)
	}
	wantIDs := []string{"claude", "codex", "grok", "opencode", "agy"}
	if len(five) != len(wantIDs) {
		t.Fatalf("len = %d, want %d", len(five), len(wantIDs))
	}
	for i, want := range wantIDs {
		if five[i].ID != want {
			t.Fatalf("five[%d].ID = %q, want %q", i, five[i].ID, want)
		}
	}
	if five[4].Name != "Antigravity" {
		t.Fatalf("five[4].Name = %q, want Antigravity", five[4].Name)
	}

	all, err := resolveProviders("all")
	if err != nil {
		t.Fatalf("resolveProviders(\"all\") 失败: %v", err)
	}
	found := false
	for _, p := range all {
		if p.ID == "agy" && p.Name == "Antigravity" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("all 中未包含 agy: %+v", idsOf(all))
	}
}

func TestParseAgyUsage(t *testing.T) {
	t.Run("dual groups prefers gemini and sorts windows", func(t *testing.T) {
		raw := `{
			"status": "SUCCESS",
			"command": {
				"data": {
					"groups": [
						{
							"id": "3p",
							"name": "Claude and GPT models",
							"buckets": [
								{"id": "3p-5h", "name": "5h", "window": "5h", "remaining_fraction": 0.1, "reset_time": "1970-01-01T00:00:00Z", "disabled": true}
							]
						},
						{
							"id": "gemini",
							"name": "Gemini Models",
							"buckets": [
								{"id": "g-monthly", "name": "Monthly", "window": "monthly", "remaining_fraction": 0.5, "reset_time": "2026-12-31T00:00:00Z", "disabled": false},
								{"id": "g-weekly", "name": "Weekly", "window": "weekly", "remaining_fraction": 0.4, "reset_time": "2026-12-10T00:00:00Z", "disabled": false},
								{"id": "g-5h", "name": "5-hour", "window": "5h", "remaining_fraction": 0.75, "reset_time": "2026-12-04T15:00:00Z", "disabled": false}
							]
						}
					]
				}
			}
		}`
		ws, err := parseAgyUsage([]byte(raw))
		if err != nil {
			t.Fatalf("parseAgyUsage 失败: %v", err)
		}
		if len(ws) != 3 {
			t.Fatalf("len = %d, want 3: %+v", len(ws), ws)
		}
		if ws[0].Label != "5小时" || math.Abs(ws[0].UsedPercent-25) > 1e-6 {
			t.Fatalf("ws[0] = %+v", ws[0])
		}
		if ws[1].Label != "本周" || math.Abs(ws[1].UsedPercent-60) > 1e-6 {
			t.Fatalf("ws[1] = %+v", ws[1])
		}
		if ws[2].Label != "本月" || math.Abs(ws[2].UsedPercent-50) > 1e-6 {
			t.Fatalf("ws[2] = %+v", ws[2])
		}
		if ws[0].ResetAt.UTC().Format(time.RFC3339) != "2026-12-04T15:00:00Z" {
			t.Fatalf("ws[0].ResetAt = %v", ws[0].ResetAt)
		}
	})

	t.Run("fallback to first non-empty group when no gemini group", func(t *testing.T) {
		raw := `{
			"status": "SUCCESS",
			"command": {
				"data": {
					"groups": [
						{"id": "empty", "name": "Empty", "buckets": []},
						{
							"id": "default",
							"name": "Default Pool",
							"buckets": [
								{"id": "pool-5h", "window": "", "remaining_fraction": 0.8, "reset_time": "2026-12-04T18:00:00Z"}
							]
						}
					]
				}
			}
		}`
		ws, err := parseAgyUsage([]byte(raw))
		if err != nil {
			t.Fatalf("parseAgyUsage 失败: %v", err)
		}
		if len(ws) != 1 || ws[0].Label != "5小时" || math.Abs(ws[0].UsedPercent-20) > 1e-6 {
			t.Fatalf("ws = %+v", ws)
		}
	})

	t.Run("omitted remaining_fraction, epoch0 reset_time, and clamping", func(t *testing.T) {
		raw := `{
			"status": "SUCCESS",
			"command": {
				"data": {
					"groups": [
						{
							"id": "gemini",
							"name": "Gemini Models",
							"buckets": [
								{"id": "g-5h", "window": "5h", "reset_time": "1970-01-01T00:00:00Z"},
								{"id": "g-weekly", "window": "weekly", "remaining_fraction": 1.3, "reset_time": "1969-12-31T23:59:59Z"},
								{"id": "g-monthly", "window": "monthly", "remaining_fraction": -0.2, "reset_time": "2026-12-31T00:00:00Z"}
							]
						}
					]
				}
			}
		}`
		ws, err := parseAgyUsage([]byte(raw))
		if err != nil {
			t.Fatalf("parseAgyUsage 失败: %v", err)
		}
		if len(ws) != 3 {
			t.Fatalf("len = %d, want 3", len(ws))
		}
		if ws[0].UsedPercent != 100 || !ws[0].ResetAt.IsZero() {
			t.Fatalf("omitted/epoch0 bucket = %+v", ws[0])
		}
		if ws[1].UsedPercent != 0 || !ws[1].ResetAt.IsZero() {
			t.Fatalf("over-1 clamp / negative epoch bucket = %+v", ws[1])
		}
		if ws[2].UsedPercent != 100 || ws[2].ResetAt.IsZero() {
			t.Fatalf("negative remaining_fraction bucket = %+v", ws[2])
		}
	})

	t.Run("NaN and Inf protection", func(t *testing.T) {
		for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			got := agyUsedPercent(v)
			if math.IsNaN(got) || math.IsInf(got, 0) || got < 0 || got > 100 {
				t.Fatalf("agyUsedPercent(%v) = %v, out of [0, 100]", v, got)
			}
		}
	})

	t.Run("errors on non-SUCCESS, empty groups, and invalid JSON", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{"non-SUCCESS", `{"status":"ERROR","message":"boom","command":{"data":{"groups":[]}}}`},
			{"empty groups", `{"status":"SUCCESS","command":{"data":{"groups":[]}}}`},
			{"no valid buckets", `{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"x","window":"daily"}]}]}}}`},
			{"invalid json", `{not-json`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if ws, err := parseAgyUsage([]byte(tc.raw)); err == nil {
					t.Fatalf("expected error, got windows %+v", ws)
				}
			})
		}
	})
}

func TestProbeAgy(t *testing.T) {
	t.Run("success and applyQuotaHierarchy", func(t *testing.T) {
		old := runAgyUsage
		t.Cleanup(func() { runAgyUsage = old })
		runAgyUsage = func(context.Context) ([]byte, error) {
			return []byte(`{
				"status": "SUCCESS",
				"command": {
					"data": {
						"groups": [{
							"name": "Gemini Models",
							"buckets": [
								{"id": "5h", "window": "5h", "remaining_fraction": 0.8, "reset_time": "2026-12-04T15:00:00Z"},
								{"id": "weekly", "window": "weekly", "reset_time": "2026-12-10T00:00:00Z"}
							]
						}]
					}
				}
			}`), nil
		}

		got := probeAgy(context.Background())
		if got.Err != nil {
			t.Fatalf("unexpected error: %v", got.Err)
		}
		if got.Name != "Antigravity" || got.Plan != "" {
			t.Fatalf("Name/Plan = %q / %q", got.Name, got.Plan)
		}
		if len(got.Windows) != 2 || math.Abs(got.Windows[0].UsedPercent-20) > 1e-6 || got.Windows[1].UsedPercent != 100 {
			t.Fatalf("windows = %+v", got.Windows)
		}

		applyQuotaHierarchy(&got)
		if got.Windows[0].UsedPercent != 100 || got.Windows[0].ConstrainedBy != "本周" {
			t.Fatalf("5小时应被本周额度限制: %+v", got.Windows[0])
		}
	})

	t.Run("runner error", func(t *testing.T) {
		old := runAgyUsage
		t.Cleanup(func() { runAgyUsage = old })
		runAgyUsage = func(context.Context) ([]byte, error) {
			return nil, errors.New("agy 不可用")
		}

		got := probeAgy(context.Background())
		if got.Name != "Antigravity" {
			t.Fatalf("Name = %q", got.Name)
		}
		if got.Err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("parse error", func(t *testing.T) {
		old := runAgyUsage
		t.Cleanup(func() { runAgyUsage = old })
		runAgyUsage = func(context.Context) ([]byte, error) {
			return []byte(`{"status":"FAILED"}`), nil
		}

		got := probeAgy(context.Background())
		if got.Err == nil {
			t.Fatal("expected parse error")
		}
	})
}

func TestAgyMarkdownNoFakeReset(t *testing.T) {
	old := runAgyUsage
	t.Cleanup(func() { runAgyUsage = old })
	runAgyUsage = func(context.Context) ([]byte, error) {
		return []byte(`{
			"status": "SUCCESS",
			"command": {
				"data": {
					"groups": [{
						"name": "Gemini Models",
						"buckets": [
							{"id": "5h", "window": "5h", "remaining_fraction": 0.7, "reset_time": "1970-01-01T00:00:00Z"},
							{"id": "weekly", "window": "weekly", "remaining_fraction": 0.5, "reset_time": "2026-12-10T00:00:00Z"}
						]
					}]
				}
			}
		}`), nil
	}

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	svc := probeAgy(context.Background())
	if svc.Err != nil {
		t.Fatalf("probeAgy 失败: %v", svc.Err)
	}
	applyQuotaHierarchy(&svc)
	md := buildMarkdown([]ServiceUsage{svc}, now)

	if !strings.Contains(md, "## Antigravity\n") {
		t.Fatalf("markdown 缺少 ## Antigravity:\n%s", md)
	}
	if !strings.Contains(md, "５小时") || !strings.Contains(md, "本周　") {
		t.Fatalf("markdown 缺少对齐的 ５小时/本周 标签:\n%s", md)
	}
	if strings.Contains(md, "即将重置") {
		t.Fatalf("epoch 0 窗口不应渲染 即将重置:\n%s", md)
	}
}

func TestExecAgyUsageErrorsAndRetry(t *testing.T) {
	oldDelay := agyRetryDelay
	agyRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { agyRetryDelay = oldDelay })

	t.Run("missing binary returns error without retry", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("PATH", tmp)
		t.Setenv("HOME", tmp)

		if _, err := execAgyUsage(context.Background()); err == nil {
			t.Fatal("expected error when agy binary is missing")
		}
	})

	t.Run("fallback to ~/.local/bin/agy and retry once on transient error", func(t *testing.T) {
		emptyPath := t.TempDir()
		home := t.TempDir()
		localBin := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(localBin, 0o755); err != nil {
			t.Fatal(err)
		}
		countFile := filepath.Join(home, "count")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" != "usage" ] || [ "$2" != "--json" ]; then
  echo "unexpected args: $*" >&2
  exit 2
fi
c=0
if [ -f %q ]; then
  IFS= read -r c < %q
fi
c=$((c + 1))
printf '%%s\n' "$c" > %q
if [ "$c" -eq 1 ]; then
  printf '⠋ loading...\rError: loadCodeAssist: EOF\n' >&2
  exit 1
fi
printf '{"status":"SUCCESS","command":{"data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"5h","window":"5h","remaining_fraction":0.9,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}\n'
`, countFile, countFile, countFile)
		binPath := filepath.Join(localBin, "agy")
		if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", emptyPath)
		t.Setenv("HOME", home)

		out, err := execAgyUsage(context.Background())
		if err != nil {
			t.Fatalf("expected retry to succeed, got: %v", err)
		}
		if !strings.Contains(string(out), `"SUCCESS"`) {
			t.Fatalf("unexpected stdout: %s", out)
		}
		rawCount, _ := os.ReadFile(countFile)
		if strings.TrimSpace(string(rawCount)) != "2" {
			t.Fatalf("expected 2 attempts, got %q", strings.TrimSpace(string(rawCount)))
		}
	})

	t.Run("do not retry on unauthenticated stderr", func(t *testing.T) {
		binDir := t.TempDir()
		countFile := filepath.Join(binDir, "count")
		script := fmt.Sprintf(`#!/bin/sh
c=0
if [ -f %q ]; then
  IFS= read -r c < %q
fi
c=$((c + 1))
printf '%%s\n' "$c" > %q
echo "Error: not signed in" >&2
exit 1
`, countFile, countFile, countFile)
		if err := os.WriteFile(filepath.Join(binDir, "agy"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("HOME", binDir)

		_, err := execAgyUsage(context.Background())
		if err == nil || !strings.Contains(err.Error(), "not signed in") {
			t.Fatalf("expected stderr summary in error, got: %v", err)
		}
		rawCount, _ := os.ReadFile(countFile)
		if strings.TrimSpace(string(rawCount)) != "1" {
			t.Fatalf("expected 1 attempt without retry, got %q", strings.TrimSpace(string(rawCount)))
		}
	})
}
