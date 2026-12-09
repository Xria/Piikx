package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	serverconfig "github.com/TNTcraftHIM/Piik/internal/server/config"
)

const currentVersion = 1

// DefaultSite, set at link time by a deployment's packaging, is approved in a
// new App configuration so that Site works without a first approval. Removing
// it later is kept like any other grant; an invalid value is ignored.
var DefaultSite string

type Config struct {
	Version             int      `json:"version"`
	LocalAccessPassword string   `json:"localAccessPassword"`
	Site                string   `json:"site,omitempty"`
	Sites               []string `json:"sites,omitempty"`
}

// Keep the published single-site field as the first entry. Additional grants
// live in the same config; consumers use one complete origin list.
func (config Config) ApprovedSites() []string {
	sites := make([]string, 0, len(config.Sites)+1)
	if config.Site != "" {
		sites = append(sites, config.Site)
	}
	return append(sites, config.Sites...)
}

func (config *Config) SetApprovedSites(sites []string) {
	config.Site = ""
	config.Sites = nil
	if len(sites) > 0 {
		config.Site = sites[0]
		config.Sites = append([]string(nil), sites[1:]...)
	}
}

func NormalizeSites(sites []string) ([]string, error) {
	normalized := []string{}
	seen := make(map[string]bool)
	for _, value := range sites {
		site, err := NormalizeSite(value)
		if err != nil || site == "" {
			return nil, errors.New("App site list is invalid")
		}
		if !seen[site] {
			normalized = append(normalized, site)
			seen[site] = true
		}
	}
	return normalized, nil
}

func DefaultPath() (string, error) {
	directory, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("find user configuration directory: %w", err)
	}
	return filepath.Join(directory, "Piik", "client.json"), nil
}

func LoadOrCreate(path string) (Config, error) {
	config, err := load(path)
	if err == nil {
		return config, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return Config{}, err
	}

	config = Config{Version: currentVersion}
	if site, err := NormalizeSite(DefaultSite); err == nil {
		config.Site = site
	}
	payload, err := encode(config)
	if err != nil {
		return Config{}, fmt.Errorf("encode App configuration: %w", err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Config{}, fmt.Errorf("create App configuration directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return load(path)
	}
	if err != nil {
		return Config{}, fmt.Errorf("create App configuration: %w", err)
	}
	if _, writeErr := file.Write(payload); writeErr != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return Config{}, fmt.Errorf("write App configuration: %w", writeErr)
	}
	if err = file.Close(); err != nil {
		return Config{}, fmt.Errorf("close App configuration: %w", err)
	}
	return config, nil
}

func Save(path string, config Config) error {
	payload, err := encode(config)
	if err != nil {
		return err
	}
	return saveFile(path, payload)
}

func saveFile(path string, payload []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create App configuration directory: %w", err)
	}
	// Keep the last readable configuration until the replacement is complete.
	// CreateTemp uses 0600 and the same directory keeps the rename on one volume.
	file, err := os.CreateTemp(filepath.Dir(path), ".piik-config-*")
	if err != nil {
		return fmt.Errorf("create App configuration replacement: %w", err)
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(payload); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return fmt.Errorf("write App configuration: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close App configuration replacement: %w", closeErr)
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("replace App configuration: %w", err)
	}
	return nil
}

// NormalizeSite returns a Site as its origin, plus its path when it is served
// below one, such as https://piik.example/piik/.
func NormalizeSite(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	parsed, err := url.Parse(value)
	sitePath, plainPath := "", false
	if err == nil {
		sitePath, plainPath = serverconfig.SitePath(parsed)
	}
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || !plainPath || namesSitePage(sitePath) ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("Piik Site must be an HTTP or HTTPS URL with an optional plain path")
	}
	origin := serverconfig.Origin(parsed)
	if origin == "" {
		return "", errors.New("Piik Site must have a valid host and port")
	}
	if sitePath == "/" {
		return origin, nil
	}
	return origin + sitePath, nil
}

// namesSitePage reports a path ending in a page of a Site, such as an
// invitation, which names a room or entry rather than where the Site is served.
func namesSitePage(sitePath string) bool {
	segments := strings.Split(strings.Trim(sitePath, "/"), "/")
	last := len(segments) - 1
	return sitePath != "/" && (segments[last] == "r" || segments[last] == "join" ||
		segments[last] == "client" || last > 0 && segments[last-1] == "r")
}

// SiteOrigin returns the origin that browsers send for pages of a normalized
// Site; App permission belongs to it, whatever path the Site is served under.
func SiteOrigin(site string) string {
	parsed, err := url.Parse(site)
	if err != nil {
		return ""
	}
	return serverconfig.Origin(parsed)
}

func load(path string) (Config, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var config Config
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&config) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
		config.Version != currentVersion {
		return Config{}, errors.New("App configuration is invalid")
	}
	if config.Site, err = NormalizeSite(config.Site); err != nil {
		return Config{}, errors.New("App configuration is invalid")
	}
	sites, err := NormalizeSites(config.ApprovedSites())
	if err != nil {
		return Config{}, err
	}
	config.SetApprovedSites(sites)
	return config, nil
}

func encode(config Config) ([]byte, error) {
	if config.Version != currentVersion {
		return nil, errors.New("App configuration is invalid")
	}
	site, err := NormalizeSite(config.Site)
	if err != nil || site != config.Site {
		return nil, errors.New("App configuration is invalid")
	}
	sites, err := NormalizeSites(config.ApprovedSites())
	if err != nil {
		return nil, err
	}
	config.SetApprovedSites(sites)
	payload, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode App configuration: %w", err)
	}
	return append(payload, '\n'), nil
}
