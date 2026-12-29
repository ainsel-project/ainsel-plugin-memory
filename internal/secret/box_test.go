package secret

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func newKey(t *testing.T) (raw []byte, b64 string) {
	t.Helper()
	raw = make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return raw, base64.StdEncoding.EncodeToString(raw)
}

func newBox(t *testing.T) *Box {
	t.Helper()
	_, k := newKey(t)
	b, err := FromEnv(k)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSealOpenRoundTrip(t *testing.T) {
	b := newBox(t)
	c, n, err := b.Seal("sk-live-123")
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Open(c, n)
	if err != nil || got != "sk-live-123" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestTwoSealsDiffer(t *testing.T) {
	b := newBox(t)
	c1, n1, err := b.Seal("same")
	if err != nil {
		t.Fatal(err)
	}
	c2, n2, err := b.Seal("same")
	if err != nil {
		t.Fatal(err)
	}
	if n1 == n2 || c1 == c2 {
		t.Fatal("two seals of one plaintext must differ (fresh nonce)")
	}
}

func TestOpenWithAnotherKeyIsUnreadable(t *testing.T) {
	c, n, err := newBox(t).Seal("x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newBox(t).Open(c, n); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("err = %v, want ErrUnreadable", err)
	}
	if _, err := newBox(t).Open("!!!", n); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("bad base64: err = %v, want ErrUnreadable", err)
	}
}

func TestFromEnvRejectsShortAndNonBase64(t *testing.T) {
	if _, err := FromEnv(""); !errors.Is(err, ErrNoKey) {
		t.Fatalf("empty: %v", err)
	}
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	if _, err := FromEnv(short); !errors.Is(err, ErrBadKey) {
		t.Fatalf("short: %v", err)
	}
	if _, err := FromEnv("not base64 !!"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("non-base64: %v", err)
	}
}

func TestBoxNeverPrintsItsKey(t *testing.T) {
	raw, k := newKey(t)
	b, err := FromEnv(k)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("box", "box", b, "val", *b)
	out := fmt.Sprintf("%v %+v %#v %v %+v %s", b, b, b, *b, *b, b) + buf.String()
	// fmt.Sprint(raw) is deliberate, not a convertible argument: on a []byte it
	// yields the decimal-list form ("[104 212 ...]") that %v emits for a leaked
	// key slice -- a distinct leak vector from string(raw), so the entry must
	// stay even though QF1010 claims it could be converted.
	for _, secret := range []string{k, string(raw), fmt.Sprint(raw), fmt.Sprintf("%x", raw), base64.RawStdEncoding.EncodeToString(raw)} { //nolint:staticcheck // QF1010 rewrite is not equivalent here
		if strings.Contains(out, secret) {
			t.Fatalf("output contains the key (%q): %s", secret, out)
		}
	}
}

func TestOpenRejectsTamperedOrMalformed(t *testing.T) {
	b := newBox(t)
	c, n, err := b.Seal("payload")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(c)
	raw[0] ^= 1
	tampered := base64.StdEncoding.EncodeToString(raw)
	short := base64.StdEncoding.EncodeToString([]byte("short"))
	for name, args := range map[string][2]string{
		"tampered ciphertext": {tampered, n},
		"wrong-length nonce":  {c, short},
		"bad base64 nonce":    {c, "!!!"},
	} {
		if _, err := b.Open(args[0], args[1]); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: err = %v, want ErrUnreadable", name, err)
		}
	}
}
