package config

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDevDeliveryRequiresIsolatedDevStateAndNoSSO(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("AppData", root)
	for _, tt := range []struct {
		name    string
		change  map[string]string
		allowed bool
	}{
		{"dev", nil, true},
		{"production", map[string]string{"IW_BACKEND_URL": DefaultBackendURL}, false},
		{"other origin", map[string]string{"IW_BACKEND_URL": DevBackendURL + ".example"}, false},
		{"other path", map[string]string{"IW_BACKEND_URL": DevBackendURL + "/api"}, false},
		{"other token", map[string]string{"IW_AGENT_TOKEN_FILE": filepath.Join(root, "agent-token")}, false},
		{"default directory", map[string]string{"IW_STATE_DIR": ""}, false},
		{"relative directory", map[string]string{"IW_STATE_DIR": "agent"}, false},
		{"SSO requested", map[string]string{"IW_SSO": "1", "IW_WATCH": "1"}, false},
		{"bad flag", map[string]string{"IW_DEV_DELIVERY": "yes"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{"IW_DEV_DELIVERY": "1", "IW_STATE_DIR": root, "IW_BACKEND_URL": DevBackendURL}
			for key, val := range tt.change {
				env[key] = val
			}
			c, err := Load(func(key string) string { return env[key] })
			if !tt.allowed || runtime.GOOS == "windows" {
				if err == nil || !strings.Contains(err.Error(), "IW_DEV_DELIVERY") {
					t.Fatal("expected an explicit pilot configuration error", err)
				}
				return
			}
			if err != nil || !c.DevDelivery || c.StateDir != filepath.Join(root, "dev-delivery") ||
				c.TokenFile != filepath.Join(c.StateDir, "agent-token") || c.OfferSSO || c.WatchOrigin != "" {
				t.Fatal("pilot affected another directory or granted a feature", err)
			}
		})
	}
	for _, origin := range []string{DefaultBackendURL, DevBackendURL} {
		env := map[string]string{"IW_STATE_DIR": root, "IW_BACKEND_URL": origin}
		c, err := Load(func(key string) string { return env[key] })
		if err != nil || c.DevDelivery || c.StateDir != root || c.TokenFile != filepath.Join(root, "agent-token") {
			t.Fatal("ordinary configuration changed", err)
		}
	}
}
