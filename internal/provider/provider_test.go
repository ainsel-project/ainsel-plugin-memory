package provider

import (
	"errors"
	"testing"
)

func TestValidate(t *testing.T) {
	if err := Validate("anthropic", ""); err != nil {
		t.Errorf("anthropic: %v", err)
	}
	if err := Validate("nope", ""); !errors.Is(err, ErrUnknown) {
		t.Errorf("nope: %v, want ErrUnknown", err)
	}
	if err := Validate("custom", " "); !errors.Is(err, ErrCustomURLRequired) {
		t.Errorf("custom without url: %v", err)
	}
	if err := Validate("custom", "https://llm.example"); err != nil {
		t.Errorf("custom with url: %v", err)
	}
}

func TestBlock(t *testing.T) {
	if got := Block("custom"); got != "customProvider" {
		t.Errorf("Block(custom) = %q", got)
	}
	if got := Block("nope"); got != "" {
		t.Errorf("Block(nope) = %q, want empty", got)
	}
}
