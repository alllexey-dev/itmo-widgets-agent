// Package config reads the agent settings from the environment and an optional KEY=VALUE file.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultBackendURL = "https://widgets.alllexey.dev"
	DevBackendURL     = "https://dev.widgets.alllexey.dev"
	FileName          = "agent.env"
)

type Config struct {
	BackendURL  string
	StateDir    string
	TokenFile   string
	Name        string
	Features    map[string]bool
	WatchOrigin string // exact official server whose new pairings offer the change checks
	OfferSSO    bool   // offer the separate optional ITMO.ID grant and the BARS check too
	DevDelivery bool   // separate dev-only retained pairing, never an upgrade of a regular login
	// UI is "auto" (a screen on a terminal, plain logs otherwise), "tui" or "plain".
	UI       string
	LogLevel slog.Level
}

// Load reads the settings. getenv is os.Getenv in production; values from the environment win over
// the file $IW_STATE_DIR/agent.env.
func Load(getenv func(string) string) (Config, error) {
	dir := getenv("IW_STATE_DIR")
	if dir == "" {
		dir = DefaultStateDir()
	}
	file, err := readFile(filepath.Join(dir, FileName))
	if err != nil {
		return Config{}, err
	}
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		if v := file[key]; v != "" {
			return v
		}
		return def
	}
	host, _ := os.Hostname()
	cfg := Config{
		BackendURL: strings.TrimRight(get("IW_BACKEND_URL", DefaultBackendURL), "/"),
		StateDir:   dir,
		TokenFile:  get("IW_AGENT_TOKEN_FILE", filepath.Join(dir, "agent-token")),
		Name:       get("IW_AGENT_NAME", host),
	}
	if err := checkBackendURL(cfg.BackendURL); err != nil {
		return Config{}, err
	}
	// A new pairing on an official Backend offers the change checks, and on production the separate
	// ITMO.ID sign-in too, unless they are turned off here. Offering grants nothing: the phone asks
	// for each of them. The dev registry has no itmo:sso, so there it has to be asked for, as does
	// everything in the delivery pilot.
	ssoAllowed, sso := false, "0"
	if cfg.BackendURL == DefaultBackendURL || cfg.BackendURL == DevBackendURL {
		flag, def := "IW_WATCH", "1"
		if cfg.BackendURL == DevBackendURL {
			if get("IW_DEV_DELIVERY", "0") != "0" {
				def = "0"
			}
			if get("IW_WATCH", "") == "" && get("IW_DEV_WATCH", "") != "" {
				flag = "IW_DEV_WATCH"
			}
		}
		switch get(flag, def) {
		case "0":
		case "1":
			cfg.WatchOrigin = cfg.BackendURL
			ssoAllowed = flag == "IW_WATCH"
			if cfg.BackendURL == DefaultBackendURL {
				sso = "1"
			}
		default:
			return Config{}, fmt.Errorf("%s must be 0 or 1", flag)
		}
	}
	switch get("IW_SSO", sso) {
	case "0":
	case "1":
		if !ssoAllowed {
			return Config{}, errors.New("IW_SSO needs the change checks (IW_WATCH) on the official Backend")
		}
		cfg.OfferSSO = true
	default:
		return Config{}, errors.New("IW_SSO must be 0 or 1")
	}
	switch get("IW_DEV_DELIVERY", "0") {
	case "0":
	case "1":
		if !deliverySupported() || cfg.BackendURL != DevBackendURL || cfg.OfferSSO ||
			!filepath.IsAbs(getenv("IW_STATE_DIR")) || get("IW_AGENT_TOKEN_FILE", "") != "" {
			return Config{}, errors.New("IW_DEV_DELIVERY requires Unix, the dev Backend, an explicit absolute IW_STATE_DIR, no custom token file and no SSO")
		}
		// Isolate all files, including the control socket and poll history.
		// Switching the flag never adopts, rewrites or removes a regular login.
		cfg.DevDelivery = true
		cfg.StateDir = filepath.Join(dir, "dev-delivery")
		cfg.TokenFile = filepath.Join(cfg.StateDir, "agent-token")
	default:
		return Config{}, errors.New("IW_DEV_DELIVERY must be 0 or 1")
	}
	if cfg.Name, err = cleanName(cfg.Name); err != nil {
		return Config{}, err
	}
	if cfg.Features, err = parseFeatures(get("IW_FEATURES", "sport")); err != nil {
		return Config{}, err
	}
	if cfg.UI, err = ParseUI(get("IW_UI", "auto")); err != nil {
		return Config{}, err
	}
	if err := cfg.LogLevel.UnmarshalText([]byte(get("IW_LOG_LEVEL", "info"))); err != nil {
		return Config{}, errors.New("IW_LOG_LEVEL must be debug, info, warn or error")
	}
	return cfg, nil
}

func deliverySupported() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "freebsd"
}

// DefaultStateDir is /data in the container, else the user's config directory.
func DefaultStateDir() string {
	if fi, err := os.Stat("/data"); err == nil && fi.IsDir() {
		return "/data"
	}
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "itmo-widgets-agent")
	}
	return "data"
}

func readFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseFile(f)
}

func parseFile(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(strings.TrimPrefix(key, "export "))
		if !ok || key == "" {
			return nil, fmt.Errorf("%s line %d: expected KEY=VALUE", FileName, n)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		out[key] = value
	}
	return out, sc.Err()
}

// ParseUI checks IW_UI and the --ui flag.
func ParseUI(s string) (string, error) {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "auto", "tui", "plain":
		return s, nil
	}
	return "", fmt.Errorf("IW_UI and --ui must be auto, tui or plain, not %q", s)
}

func parseFeatures(s string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, f := range strings.Split(s, ",") {
		f = strings.ToLower(strings.TrimSpace(f))
		// Ignore the retired entry in existing configurations. A previous
		// friends-only installation must never silently become a sport agent.
		if f == "" || f == "friends" {
			continue
		}
		if f != "sport" {
			return nil, fmt.Errorf("IW_FEATURES: unknown feature %q (known: sport)", f)
		}
		out[f] = true
	}
	return out, nil
}

// checkBackendURL allows plain http only for loopback, so the agent token never crosses a network in the clear.
func checkBackendURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.User != nil {
		return errors.New("IW_BACKEND_URL must be an https URL without query or credentials")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if h := u.Hostname(); h == "localhost" || h == "127.0.0.1" || h == "::1" {
			return nil
		}
	}
	return errors.New("IW_BACKEND_URL must use https")
}

func cleanName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = "agent"
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", errors.New("IW_AGENT_NAME must not contain control characters")
	}
	for utf8.RuneCountInString(s) > 60 {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return strings.TrimSpace(s), nil
}
