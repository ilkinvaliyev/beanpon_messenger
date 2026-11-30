package gamealert

import (
	"strings"
	"testing"
	"time"
)

func TestInQuiet(t *testing.T) {
	// 2026-11-30 20:30 UTC = 00:30 in Baku (UTC+4).
	now := time.Date(2026, 11, 30, 20, 30, 0, 0, time.UTC)
	cases := []struct {
		tz       string
		from, to int
		want     bool
	}{
		{"Asia/Baku", 23 * 60, 9 * 60, true},     // crosses midnight, inside
		{"UTC", 23 * 60, 9 * 60, false},          // 20:30 UTC, outside
		{"Asia/Baku", 1 * 60, 9 * 60, false},     // 00:30 is before 01:00
		{"Asia/Baku", 0, 60, true},               // same-day window
		{"Asia/Baku", 600, 600, false},           // empty window
		{"No/Such_Zone", 20 * 60, 21 * 60, true}, // unknown zone = UTC
	}
	for _, c := range cases {
		if got := inQuiet(now, c.tz, c.from, c.to); got != c.want {
			t.Fatalf("%s %d→%d: %v, want %v", c.tz, c.from, c.to, got, c.want)
		}
	}
	if !validZone("Asia/Baku") || validZone("") || validZone("Nowhere/Land") {
		t.Fatal("validZone")
	}
}

func TestVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"game":"durak","code":"K7QDM"}`)
	sig := sign("s3cret", now.Unix(), body)
	ts := "1800000000"
	if !verify("s3cret", ts, sig, body, now) {
		t.Fatal("a good signature was refused")
	}
	if verify("other", ts, sig, body, now) || verify("s3cret", ts, sig, []byte(`{}`), now) ||
		verify("s3cret", ts, sig, body, now.Add(5*time.Minute)) || verify("", ts, sig, body, now) {
		t.Fatal("a bad signature passed")
	}
}

func TestRenderPush(t *testing.T) {
	for lang := range supportedLangs {
		for _, game := range Games {
			title, body := renderPush(lang, game, "aysel", "1", "4")
			if title == "" || body == "" || strings.Contains(title+body, "{") {
				t.Fatalf("%s/%s: %q / %q", lang, game, title, body)
			}
			if !strings.Contains(body, "aysel") || !strings.Contains(body, "1/4") {
				t.Fatalf("%s/%s: %q", lang, game, body)
			}
		}
	}
	if title, _ := renderPush("az", "chess", "a", "1", "2"); !strings.HasPrefix(title, "Şahmat") {
		t.Fatalf("title: %q", title)
	}
}
