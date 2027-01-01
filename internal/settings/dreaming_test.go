package settings

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
)

func TestValidateNamesTheMissingField(t *testing.T) {
	ok := Settings{Provider: "anthropic", Model: "claude-x"}
	if err := ValidateDreaming(ok); err != nil {
		t.Fatalf("valid settings: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Settings)
		want string
	}{
		{"provider", func(s *Settings) { s.Provider = "" }, "provider is required"},
		{"model", func(s *Settings) { s.Model = "" }, "model is required"},
		{"unknown provider", func(s *Settings) { s.Provider = "nope" }, "nope"},
		{"custom url", func(s *Settings) { s.Provider = "custom" }, "url"},
		{"output limit", func(s *Settings) { s.MaxOutputTokens = 512 }, "maxOutputTokens"},
		{"frequency", func(s *Settings) { s.Frequency = "hourly" }, "frequency"},
		{"time", func(s *Settings) { s.StartTime = "25:00" }, "startTime"},
		{"weekday", func(s *Settings) { s.StartWeekday = 7 }, "startWeekday"},
	}
	for _, c := range cases {
		s := ok
		c.mut(&s)
		err := ValidateDreaming(s)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(c.want)) {
			t.Errorf("%s: err = %v, want it to mention %q", c.name, err, c.want)
		}
	}
	if got := (Settings{}).Normalize(); got.Frequency != "daily" || got.StartTime != "02:00" {
		t.Errorf("Normalize = %q %q", got.Frequency, got.StartTime)
	}
}

func at(t *testing.T, v string) time.Time {
	t.Helper()
	x, err := time.Parse(time.RFC3339, v)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestNextRoundAtDaily(t *testing.T) {
	s := Settings{}
	if got, want := NextRoundAt(s, at(t, "2026-11-21T01:59:00Z")), at(t, "2026-11-21T02:00:00Z"); !got.Equal(want) {
		t.Errorf("before = %v, want %v", got, want)
	}
	if got, want := NextRoundAt(s, at(t, "2026-11-21T02:00:00Z")), at(t, "2026-11-22T02:00:00Z"); !got.Equal(want) {
		t.Errorf("at = %v, want %v", got, want)
	}
}

func TestNextRoundAtEveryTwoDaysUsesUnixDays(t *testing.T) {
	s := Settings{Frequency: "every-2-days"}
	d := at(t, "2026-10-29T00:00:00Z")
	for i := 0; i < 12; i++ {
		got := NextRoundAt(s, d)
		if !got.After(d) || (got.Unix()/86400)%2 != 0 {
			t.Fatalf("after %v got %v (unix day %d)", d, got, got.Unix()/86400)
		}
		if gap := got.Sub(d); gap > 48*time.Hour+time.Second {
			t.Fatalf("after %v skipped to %v", d, got)
		}
		d = got
	}
	// Consecutive rounds are exactly two days apart, across 31 -> 1.
	a := NextRoundAt(s, at(t, "2026-10-30T12:00:00Z"))
	b := NextRoundAt(s, a)
	if b.Sub(a) != 48*time.Hour {
		t.Errorf("rounds %v and %v are not two days apart", a, b)
	}
}

func TestNextRoundAtWeekly(t *testing.T) {
	s := Settings{Frequency: "weekly", StartWeekday: 3, StartTime: "21:30"}
	// 2026-11-21 is a Saturday; the next Wednesday is the 25th.
	if got, want := NextRoundAt(s, at(t, "2026-11-21T10:00:00Z")), at(t, "2026-11-25T21:30:00Z"); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := NextRoundAt(s, at(t, "2026-11-25T21:30:00Z")), at(t, "2026-12-02T21:30:00Z"); !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSettingsBodyNeverHoldsPlainKey(t *testing.T) {
	const plain = "sk-live-super-secret-123"
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	box, err := secret.FromEnv(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	c, n, err := box.Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	s := openTest(t, t.TempDir())
	ctx := context.Background()
	got, err := s.Update(ctx, "me", func(v *Settings) { v.KeyCipher, v.KeyNonce, v.KeyVersion = c, n, 1 })
	if err != nil {
		t.Fatal(err)
	}
	if !got.KeySet() {
		t.Error("KeySet = false after storing a sealed key")
	}
	var body string
	if err := s.db.QueryRowContext(ctx, `SELECT body FROM settings WHERE id = 1`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, plain) {
		t.Fatalf("body holds the plain key: %s", body)
	}
	if !strings.Contains(body, c) {
		t.Errorf("body lacks the ciphertext: %s", body)
	}
	back, _ := s.Get(ctx)
	if open, err := box.Open(back.KeyCipher, back.KeyNonce); err != nil || open != plain {
		t.Errorf("Open = %q, %v", open, err)
	}
	// Clearing the key removes it from the body.
	if _, err := s.Update(ctx, "me", func(v *Settings) { v.KeyCipher, v.KeyNonce = "", "" }); err != nil {
		t.Fatal(err)
	}
	_ = s.db.QueryRowContext(ctx, `SELECT body FROM settings WHERE id = 1`).Scan(&body)
	if strings.Contains(body, "keyCipher") {
		t.Errorf("cleared key still in body: %s", body)
	}
}
