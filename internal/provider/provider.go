// Package provider is the hub's LLM provider registry as the plugin knows it: which
// llm.provider ids exist and which agent-body block carries each one's credentials.
// It sits apart from setup so that the settings package can validate a provider
// without importing setup, which itself reads the settings.
package provider

import (
	"errors"
	"fmt"
	"strings"
)

// blocks maps the hub's llm.provider ids (shared agent_types.go) to the agent-body
// block that carries each one's credentials.
var blocks = map[string]string{
	"ollama-cloud": "ollamaCloud", "opencode": "openCode", "alibaba-cloud": "alibabaCloud",
	"openai": "openAI", "anthropic": "anthropic", "google": "google", "custom": "customProvider",
}

// ErrUnknown is a provider id outside the hub's registry.
var ErrUnknown = errors.New("setup: unknown LLM provider")

// ErrCustomURLRequired is a "custom" provider without the base URL it needs.
var ErrCustomURLRequired = errors.New("setup: a custom provider needs its URL")

// Validate checks a provider id against the registry and that "custom" carries its URL.
func Validate(provider, customURL string) error {
	if _, ok := blocks[provider]; !ok {
		return fmt.Errorf("%w %q", ErrUnknown, provider)
	}
	if provider == "custom" && strings.TrimSpace(customURL) == "" {
		return ErrCustomURLRequired
	}
	return nil
}

// Block is the agent-body block that carries the provider's credentials, or "" for
// an unknown provider.
func Block(provider string) string { return blocks[provider] }
