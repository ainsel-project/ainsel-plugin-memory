package settings

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/provider"
)

// The round frequencies the setting accepts.
const (
	FrequencyDaily       = "daily"
	FrequencyEveryTwoDay = "every-2-days"
	FrequencyWeekly      = "weekly"

	defaultStartTime = "02:00"
)

// MinMaxOutputTokens is the smallest output limit the hub's Agent schema accepts.
const MinMaxOutputTokens = 1024

// ValidateMaxOutputTokens accepts 0 (the hub's default) or a limit the hub takes.
func ValidateMaxOutputTokens(n int) error {
	if n != 0 && n < MinMaxOutputTokens {
		return fmt.Errorf("maxOutputTokens must be at least %d, or 0 for the default", MinMaxOutputTokens)
	}
	return nil
}

// KeySet reports whether a sealed LLM key is stored.
func (s Settings) KeySet() bool { return s.KeyCipher != "" && s.KeyNonce != "" }

// Normalize fills the schedule defaults: daily at 02:00 when frequency or start time is empty.
func (s Settings) Normalize() Settings {
	if s.Frequency == "" {
		s.Frequency = FrequencyDaily
	}
	if s.StartTime == "" {
		s.StartTime = defaultStartTime
	}
	return s
}

// ValidateDreaming checks the dreaming fields of the normalized settings and names the
// first one that is missing or out of range.
func ValidateDreaming(s Settings) error {
	s = s.Normalize()
	if strings.TrimSpace(s.Provider) == "" {
		return errors.New("provider is required")
	}
	if strings.TrimSpace(s.Model) == "" {
		return errors.New("model is required")
	}
	if err := provider.Validate(s.Provider, s.CustomURL); err != nil {
		return err
	}
	if err := ValidateMaxOutputTokens(s.MaxOutputTokens); err != nil {
		return err
	}
	return ValidateSchedule(s)
}

// ValidateSchedule checks the frequency, start time and start weekday of the normalized
// settings and names the first one out of range.
func ValidateSchedule(s Settings) error {
	s = s.Normalize()
	switch s.Frequency {
	case FrequencyDaily, FrequencyEveryTwoDay, FrequencyWeekly:
	default:
		return fmt.Errorf("frequency %q is not one of daily, every-2-days, weekly", s.Frequency)
	}
	if _, _, err := parseClock(s.StartTime); err != nil {
		return fmt.Errorf("startTime %q is not HH:MM", s.StartTime)
	}
	if s.StartWeekday < 0 || s.StartWeekday > 6 {
		return fmt.Errorf("startWeekday %d is not in 0..6 (0 is Sunday)", s.StartWeekday)
	}
	return nil
}

func parseClock(v string) (h, m int, err error) {
	t, err := time.Parse("15:04", v)
	if err != nil || len(v) != 5 {
		return 0, 0, errors.New("bad time")
	}
	return t.Hour(), t.Minute(), nil
}

// NextRoundAt returns the first due instant strictly after `after`, in UTC. Daily is
// every day at the start time; every-2-days only on days whose unix-day number is even
// (so the cadence never restarts at a month boundary); weekly on StartWeekday.
// Settings that fail validation of the schedule fields fall back to the defaults.
func NextRoundAt(s Settings, after time.Time) time.Time {
	s = s.Normalize()
	h, m, err := parseClock(s.StartTime)
	if err != nil {
		h, m, _ = parseClock(defaultStartTime)
	}
	after = after.UTC()
	day := time.Date(after.Year(), after.Month(), after.Day(), 0, 0, 0, 0, time.UTC)
	for i := 0; i < 15; i++ {
		cand := day.AddDate(0, 0, i).Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
		if !cand.After(after) {
			continue
		}
		switch s.Frequency {
		case FrequencyEveryTwoDay:
			if (cand.Unix()/86400)%2 != 0 {
				continue
			}
		case FrequencyWeekly:
			if int(cand.Weekday()) != s.StartWeekday {
				continue
			}
		}
		return cand
	}
	return time.Time{}
}
