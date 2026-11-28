// Package config reads gofer-cli settings from flags, the environment and the
// config file, in that order of precedence.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/noir017/gofer-cli/internal/model"
)

// Environment variables read by Load.
const (
	EnvURL         = "GOFER_URL"
	EnvUser        = "GOFER_USER"
	EnvPassword    = "GOFER_PASSWORD"
	EnvPasswordCmd = "GOFER_PASSWORD_CMD"
	EnvTOTPSecret  = "GOFER_TOTP_SECRET"
	EnvForwardsCmd = "GOFER_FORWARDS_CMD"
	EnvConfigFile  = "GOFER_CONFIG"
	EnvCacheDir    = "GOFER_CACHE_DIR"
)

// Config is everything the client needs. Nothing here has a default that
// points at a real server or account.
type Config struct {
	URL         string // GOFER_URL, e.g. https://gofer.example.com
	User        string // GOFER_USER
	Password    string // GOFER_PASSWORD
	PasswordCmd string // GOFER_PASSWORD_CMD: run with sh -c, stdout (trimmed) is the password
	TOTPSecret  string // GOFER_TOTP_SECRET: base32, for accounts with 2FA
	Forwards    map[string]string
	ForwardsCmd string // GOFER_FORWARDS_CMD: run with sh -c, stdout maps forwarded addresses to target accounts
	ConfigFile  string // GOFER_CONFIG, default $XDG_CONFIG_HOME/gofer-cli/config.toml
	CacheDir    string // GOFER_CACHE_DIR, default $XDG_CACHE_HOME/gofer-cli (session cookie, 0600)
}

// Load fills a Config from the environment and the config file. Fields already
// set in base (from flags) win.
func Load(base Config) (Config, error) {
	cfg := base
	if cfg.URL == "" {
		cfg.URL = os.Getenv(EnvURL)
	}
	if cfg.User == "" {
		cfg.User = os.Getenv(EnvUser)
	}
	if cfg.Password == "" {
		cfg.Password = os.Getenv(EnvPassword)
	}
	if cfg.PasswordCmd == "" {
		cfg.PasswordCmd = os.Getenv(EnvPasswordCmd)
	}
	if cfg.TOTPSecret == "" {
		cfg.TOTPSecret = os.Getenv(EnvTOTPSecret)
	}
	if cfg.ForwardsCmd == "" {
		cfg.ForwardsCmd = os.Getenv(EnvForwardsCmd)
	}
	if cfg.ConfigFile == "" {
		cfg.ConfigFile = os.Getenv(EnvConfigFile)
	}
	if cfg.CacheDir == "" {
		cfg.CacheDir = os.Getenv(EnvCacheDir)
	}

	// A config file named on the command line or in the environment must
	// exist; the default one is optional.
	explicitFile := cfg.ConfigFile != ""
	if !explicitFile {
		cfg.ConfigFile = defaultConfigFile()
	}
	if cfg.ConfigFile != "" {
		doc, err := readConfigFile(cfg.ConfigFile, explicitFile)
		if err != nil {
			return Config{}, err
		}
		values := doc.values
		if cfg.URL == "" {
			cfg.URL = values["url"]
		}
		if cfg.User == "" {
			cfg.User = values["user"]
		}
		if cfg.Password == "" {
			cfg.Password = values["password"]
		}
		if cfg.PasswordCmd == "" {
			cfg.PasswordCmd = values["password_cmd"]
		}
		if cfg.TOTPSecret == "" {
			cfg.TOTPSecret = values["totp_secret"]
		}
		if cfg.ForwardsCmd == "" {
			cfg.ForwardsCmd = values["forwards_cmd"]
		}
		for section := range doc.sections {
			if section != "forwards" {
				return Config{}, fmt.Errorf("%w: %s: unknown section [%s]", model.ErrConfig, cfg.ConfigFile, section)
			}
		}
		if len(doc.sections["forwards"]) > 0 {
			merged := make(map[string]string, len(doc.sections["forwards"])+len(cfg.Forwards))
			for src, dst := range doc.sections["forwards"] {
				merged[src] = dst
			}
			for src, dst := range cfg.Forwards {
				merged[src] = dst
			}
			cfg.Forwards = merged
		}
	}

	cfg.URL = strings.TrimSpace(cfg.URL)
	cfg.User = strings.TrimSpace(cfg.User)
	cfg.PasswordCmd = strings.TrimSpace(cfg.PasswordCmd)
	cfg.TOTPSecret = strings.TrimSpace(cfg.TOTPSecret)
	cfg.ForwardsCmd = strings.TrimSpace(cfg.ForwardsCmd)
	if cfg.CacheDir == "" {
		cfg.CacheDir = defaultCacheDir()
	}

	if err := validate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ResolvePassword returns Password, or runs PasswordCmd.
func (c Config) ResolvePassword() (string, error) {
	if c.Password != "" {
		return c.Password, nil
	}
	if c.PasswordCmd == "" {
		return "", fmt.Errorf("%w: set %s or %s", model.ErrConfig, EnvPassword, EnvPasswordCmd)
	}
	cmd := exec.Command("sh", "-c", c.PasswordCmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.IndexByte(msg, '\n'); i >= 0 {
			msg = strings.TrimSpace(msg[:i])
		}
		if runes := []rune(msg); len(runes) > 200 {
			msg = string(runes[:200])
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%w: %s failed: %s", model.ErrConfig, EnvPasswordCmd, msg)
	}
	password := strings.TrimSpace(stdout.String())
	if password == "" {
		return "", fmt.Errorf("%w: %s printed nothing", model.ErrConfig, EnvPasswordCmd)
	}
	return password, nil
}

// ResolveForwards returns a normalized map of forwarded address -> target
// account (email or id). ForwardsCmd runs when set, and static Forwards entries
// override any matching key from the command.
func (c Config) ResolveForwards() (map[string]string, error) {
	out := make(map[string]string)
	if c.ForwardsCmd != "" {
		cmd := exec.Command("sh", "-c", c.ForwardsCmd)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			msg := strings.TrimSpace(stderr.String())
			if i := strings.IndexByte(msg, '\n'); i >= 0 {
				msg = strings.TrimSpace(msg[:i])
			}
			if runes := []rune(msg); len(runes) > 200 {
				msg = string(runes[:200])
			}
			if msg == "" {
				msg = err.Error()
			}
			return nil, fmt.Errorf("%w: %s failed: %s", model.ErrConfig, EnvForwardsCmd, msg)
		}
		parsed, err := parseForwardsOutput(stdout.String())
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", model.ErrConfig, EnvForwardsCmd, err)
		}
		for src, dst := range parsed {
			out[src] = dst
		}
	}
	for src, dst := range c.Forwards {
		src = strings.ToLower(strings.TrimSpace(src))
		dst = strings.TrimSpace(dst)
		if src == "" || dst == "" {
			continue
		}
		out[src] = dst
	}
	return out, nil
}

func parseForwardsOutput(text string) (map[string]string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, nil
	}
	out := make(map[string]string)
	if strings.HasPrefix(trimmed, "{") {
		var raw map[string]string
		if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
			return nil, fmt.Errorf("invalid JSON: %v", err)
		}
		for src, dst := range raw {
			src = strings.ToLower(strings.TrimSpace(src))
			dst = strings.TrimSpace(dst)
			if src == "" || dst == "" {
				continue
			}
			out[src] = dst
		}
		return out, nil
	}
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("line %d: expected 'source target'", i+1)
		}
		src := strings.ToLower(strings.TrimSpace(fields[0]))
		dst := strings.TrimSpace(fields[1])
		if src != "" && dst != "" {
			out[src] = dst
		}
	}
	return out, nil
}

func validate(cfg Config) error {
	if cfg.URL == "" {
		return fmt.Errorf("%w: set %s", model.ErrConfig, EnvURL)
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("%w: %s must be an http(s) URL", model.ErrConfig, EnvURL)
	}
	if cfg.User == "" {
		return fmt.Errorf("%w: set %s", model.ErrConfig, EnvUser)
	}
	// A password is only needed when a sign-in actually happens: a cached
	// session, or a command like logout, works without one.
	return nil
}

func readConfigFile(path string, required bool) (tomlFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !required {
			return tomlFile{}, nil
		}
		return tomlFile{}, fmt.Errorf("%w: read %s: %v", model.ErrConfig, path, err)
	}
	doc, err := parseTOMLFile(string(data))
	if err != nil {
		return tomlFile{}, fmt.Errorf("%w: %s: %v", model.ErrConfig, path, err)
	}
	return doc, nil
}

func defaultConfigFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "gofer-cli", "config.toml")
}

func defaultCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "gofer-cli")
}
