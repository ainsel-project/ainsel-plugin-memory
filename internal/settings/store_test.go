package settings

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func openTest(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenStoreRefusesEmptyDir(t *testing.T) {
	if _, err := OpenStore(""); err == nil {
		t.Fatal("OpenStore(\"\") succeeded, want an error")
	}
}

func TestGetOnAFreshStoreIsZero(t *testing.T) {
	s := openTest(t, t.TempDir())
	got, err := s.Get(context.Background())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.MemoryAll {
		t.Error("MemoryAll = true on a fresh store")
	}
	if got.Excluded == nil || len(got.Excluded) != 0 {
		t.Errorf("Excluded = %#v, want non-nil and empty", got.Excluded)
	}
}

func TestUpdateRoundTripsAndStamps(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	ret, err := s.Update(ctx, "u-admin", func(v *Settings) {
		v.MemoryAll = true
		v.Excluded = []string{"a-2", "a-1", "a-2"}
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, err := s.Get(ctx)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(ret, got) {
		t.Errorf("Update returned %+v, Get returned %+v", ret, got)
	}
	if !got.MemoryAll {
		t.Error("MemoryAll = false, want true")
	}
	if want := []string{"a-2", "a-1"}; !reflect.DeepEqual(got.Excluded, want) {
		t.Errorf("Excluded = %v, want %v", got.Excluded, want)
	}
	if got.UpdatedBy != "u-admin" {
		t.Errorf("UpdatedBy = %q, want u-admin", got.UpdatedBy)
	}
	if d := time.Since(got.UpdatedAt); d < 0 || d > 5*time.Second {
		t.Errorf("UpdatedAt = %v, not within 5s of now", got.UpdatedAt)
	}
}

func TestSettingsSurviveReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, "u-1", func(v *Settings) {
		v.MemoryAll = true
		v.Excluded = []string{"a-1"}
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2 := openTest(t, dir)
	got, err := s2.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.MemoryAll || !reflect.DeepEqual(got.Excluded, []string{"a-1"}) || got.UpdatedBy != "u-1" {
		t.Errorf("after reopen got %+v", got)
	}
}

func TestIsExcluded(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	if _, err := s.Update(ctx, "u", func(v *Settings) { v.Excluded = []string{"a-1", "a-2"} }); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"a-1": true, "a-2": true, "a-3": false} {
		got, err := s.IsExcluded(ctx, id)
		if err != nil {
			t.Fatalf("IsExcluded(%s): %v", id, err)
		}
		if got != want {
			t.Errorf("IsExcluded(%s) = %v, want %v", id, got, want)
		}
	}
}

func TestUnknownBodyFieldsAreKept(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (id, body, updated_at, updated_by) VALUES (1, ?, 0, 'newer')`,
		`{"memoryAll":true,"future":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, "u", func(v *Settings) { v.Excluded = []string{"a-1"} }); err != nil {
		t.Fatal(err)
	}
	var body string
	if err := s.db.QueryRowContext(ctx, `SELECT body FROM settings WHERE id = 1`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"future":1`) {
		t.Errorf("body %s lost the unknown field", body)
	}
	got, _ := s.Get(ctx)
	if !got.MemoryAll || !reflect.DeepEqual(got.Excluded, []string{"a-1"}) {
		t.Errorf("typed fields wrong after update: %+v", got)
	}
}
