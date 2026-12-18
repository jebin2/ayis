package config

import "testing"

func TestAnNtfyTokenIsCheckedAsOneAndATailscaleTokenAsOne(t *testing.T) {
	for _, c := range []struct{ key, v, want string }{
		{"GAME_NTFY_TOKEN", "", ""},
		{"GAME_NTFY_TOKEN", "tk_AgQdq7mVBoFD37zQVN29RhuMzNIz2", ""},
		{"GAME_NTFY_TOKEN", "tskey-api-abc123", "does not look like an ntfy access token (tk_...)"},
		{"GAME_NTFY_TOKEN", "tk_ bad", "does not look like an ntfy access token (tk_...)"},
		{"TAILSCALE_API_KEY", "tk_AgQdq7mVBoFD37zQVN29RhuMzNIz2", "does not look like a Tailscale token"},
		{"TAILSCALE_API_KEY", "tskey-api-abc123", ""},
		{"VAST_API_KEY", "", ""},
		{"VAST_API_KEY", "short", "does not look like a Vast.ai API key"},
		{"VAST_API_KEY", "bad key with spaces here", "does not look like a Vast.ai API key"},
		{"VAST_API_KEY", "abcdef0123456789abcdef0123456789", ""},
	} {
		if got := Validate(c.key, c.v); got != c.want {
			t.Errorf("%s=%q: %q, want %q", c.key, c.v, got, c.want)
		}
	}
	if !IsAccount("GAME_NTFY_TOKEN") {
		t.Error("the token travels with the URL: both are account settings")
	}
	if !IsLocal("VAST_API_KEY") || !Secrets["VAST_API_KEY"] {
		t.Error("VAST_API_KEY must stay local and in the secret store")
	}
}
