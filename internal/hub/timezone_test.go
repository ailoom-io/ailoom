package hub

import (
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
)

func TestHubConfigEffectiveLocation(t *testing.T) {
	loc, err := (&config.HubConfig{}).EffectiveLocation()
	if err != nil || loc != time.Local {
		t.Fatalf("empty timezone should default to time.Local, got loc=%v err=%v", loc, err)
	}

	loc, err = (&config.HubConfig{Timezone: "Local"}).EffectiveLocation()
	if err != nil || loc != time.Local {
		t.Fatalf("Local timezone should resolve to time.Local, got loc=%v err=%v", loc, err)
	}

	sh, err := (&config.HubConfig{Timezone: "Asia/Shanghai"}).EffectiveLocation()
	if err != nil || sh.String() != "Asia/Shanghai" {
		t.Fatalf("expected Asia/Shanghai, got loc=%v err=%v", sh, err)
	}

	ist, err := (&config.HubConfig{Timezone: "Asia/Kolkata"}).EffectiveLocation()
	if err != nil || ist.String() != "Asia/Kolkata" {
		t.Fatalf("expected Asia/Kolkata, got loc=%v err=%v", ist, err)
	}
	ref := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	if got := formatLocationLabel(ist, ref); got != "Asia/Kolkata (UTC+5:30)" {
		t.Fatalf("expected half-hour offset label, got %q", got)
	}

	if _, err := (&config.HubConfig{Timezone: "Invalid/Zone"}).EffectiveLocation(); err == nil {
		t.Fatalf("expected error for invalid timezone")
	}
}

func TestSQLiteUsageDailyRespectsStatsLocation(t *testing.T) {
	// 2026-12-30T19:00:00Z is:
	//   - UTC:           2026-12-30
	//   - Asia/Kolkata:  2026-12-31 00:30:00 (+05:30)
	//   - Asia/Shanghai: 2026-12-31 03:00:00 (+08:00)
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatalf("load Asia/Kolkata: %v", err)
	}
	day, month := timestampDayMonth("2026-12-30T19:00:00Z", ist)
	if day != "2026-12-31" || month != "2026-12" {
		t.Fatalf("expected 2026-12-31 / 2026-12 in Asia/Kolkata, got %s / %s", day, month)
	}

	sq, err := NewSQLiteStore(":memory:", "", "", nil)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer sq.Close()
	sq.SetLocation(ist)

	nowIST := time.Now().In(ist)
	todayIST := nowIST.Format("2006-01-02")
	// Record an entry at 00:15 local IST time today (which is yesterday in UTC: 18:45Z).
	tsIST := time.Date(nowIST.Year(), nowIST.Month(), nowIST.Day(), 0, 15, 0, 0, ist).UTC().Format(time.RFC3339)
	sq.Record(RequestLogEntry{
		Timestamp:   tsIST,
		Method:      "POST",
		Path:        "/v1/chat/completions",
		Status:      200,
		CallerType:  "api_key",
		CallerID:    "key-ist",
		CallerName:  "ist-user",
		Service:     "svc-test",
		TotalTokens: 123,
	})
	sq.Flush()

	dayStart := time.Date(nowIST.Year(), nowIST.Month(), nowIST.Day(), 0, 0, 0, 0, ist).Format(time.RFC3339)
	if got := sq.KeyTokenUsageSince("key-ist", dayStart); got != 123 {
		t.Fatalf("expected 123 tokens for today in IST, got %d", got)
	}

	report := sq.UsageSummary(7, "key-ist")
	if report.Timezone != "Asia/Kolkata (UTC+5:30)" {
		t.Fatalf("unexpected report timezone: %q", report.Timezone)
	}
	foundToday := false
	for _, dp := range report.Daily {
		if dp.Date == todayIST && dp.TotalTokens == 123 {
			foundToday = true
		}
	}
	if !foundToday {
		t.Fatalf("expected 123 tokens bucketed on %s (IST), daily=%+v", todayIST, report.Daily)
	}
}
