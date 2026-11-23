package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenCodeKeyFromAuthJSON(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", `{}`, ""},
		{"v1 go", `{"opencode-go":{"type":"api","key":"go-key"},"opencode":{"type":"api","key":"console-key"}}`, "go-key"},
		{"v1 key type", `{"opencode-go":{"type":"key","key":"go-key"}}`, "go-key"},
		{"v1 apiKey", `{"opencode":{"apiKey":"console-key"}}`, "console-key"},
		{"ignore oauth", `{"opencode-go":{"type":"oauth","key":"nope","access":"tok"}}`, ""},
		{
			"v2 active",
			`{"version":2,"active":{"opencode-go":"b"},"accounts":{"opencode-go":{"a":{"type":"key","key":"old"},"b":{"type":"key","key":"new"}}}}`,
			"new",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := opencodeKeyFromAuthJSON([]byte(tc.raw)); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestOpenCodeKeyFromDB(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 不在 PATH")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.db")
	sql := `CREATE TABLE credential (
		id text PRIMARY KEY,
		integration_id text,
		label text NOT NULL,
		value text NOT NULL,
		active integer,
		time_created integer NOT NULL,
		time_updated integer NOT NULL
	);
	INSERT INTO credential VALUES
		('console','opencode','API key','{"type":"key","key":"console-key"}',1,1,10),
		('old','opencode-go','API key','{"type":"key","key":"old-go"}',1,1,20),
		('new','opencode-go','API key','{"type":"key","key":"new-go"}',0,1,30);`
	cmd := exec.Command("sqlite3", path, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
	got, ok := opencodeKeyFromDB("sqlite3", path)
	if !ok {
		t.Fatal("读库失败")
	}
	if got != "old-go" {
		t.Fatalf("got %q，应优先用仍在生效的 opencode-go key", got)
	}
}

func TestOpenCodeWindows(t *testing.T) {
	var resp opencodeUsageResponse
	resp.Usage.Rolling = &opencodeMeter{Percent: 30, ResetsAt: "2026-11-21T15:00:00.000Z"}
	resp.Usage.Weekly = &opencodeMeter{Percent: 100, Status: "rate-limited", ResetsAt: "2026-11-23T00:00:00.000Z"}
	resp.Usage.Monthly = &opencodeMeter{Percent: 50, ResetsAt: "2026-12-01T00:00:00.000Z"}
	got := opencodeWindows(resp)
	if len(got) != 3 || got[0].Label != "5小时" || got[0].UsedPercent != 30 || got[1].Label != "本周" || got[2].Label != "本月" {
		t.Fatalf("windows = %+v", got)
	}
	if got[0].ResetAt.UTC().Format(time.RFC3339) != "2026-11-21T15:00:00Z" {
		t.Fatalf("reset = %s", got[0].ResetAt)
	}
}

func TestProbeOpenCode(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"rolling":{"status":"ok","percent":4,"resetsAt":"2026-11-23T12:00:00Z"},"weekly":{"status":"ok","percent":12,"resetsAt":"2026-11-24T00:00:00Z"},"monthly":{"status":"rate-limited","resetsAt":"2026-12-01T00:00:00Z"}}}`))
	}))
	defer srv.Close()

	oldURL := opencodeUsageURL
	oldKey := lookupOpenCodeAPIKey
	t.Cleanup(func() {
		opencodeUsageURL = oldURL
		lookupOpenCodeAPIKey = oldKey
	})
	opencodeUsageURL = srv.URL
	lookupOpenCodeAPIKey = func() (string, error) { return "test-key", nil }

	got := probeOpenCode(context.Background())
	if got.Err != nil {
		t.Fatal(got.Err)
	}
	if auth != "Bearer test-key" {
		t.Fatalf("Authorization = %q", auth)
	}
	if got.Name != "OpenCode" || got.Plan != "Go" {
		t.Fatalf("name/plan = %s / %s", got.Name, got.Plan)
	}
	if len(got.Windows) != 3 || got.Windows[2].UsedPercent != 100 || got.Windows[2].Label != "本月" {
		t.Fatalf("windows = %+v", got.Windows)
	}
	applyQuotaHierarchy(&got)
	if got.Windows[0].UsedPercent != 100 || got.Windows[0].ConstrainedBy != "本月" {
		t.Fatalf("5小时应被本月额度盖住: %+v", got.Windows[0])
	}
}

func TestResolveProvidersIncludesOpenCode(t *testing.T) {
	ps, err := resolveProviders("opencode")
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 || ps[0].ID != "opencode" || ps[0].Name != "OpenCode" {
		t.Fatalf("providers = %+v", ps)
	}
}
