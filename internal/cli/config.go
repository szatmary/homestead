package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ClientConfig is the login that homestead login saves, and that every
// remote command uses: which node to call, the token to send it, and the
// cluster CA that the user confirmed, the only CA the remote commands trust
// (spec §5, "How the command-line tool trusts the cluster"). It is kept in
// <ConfigDir>/homestead/client.json, which only its user can read, as it
// holds the token.
type ClientConfig struct {
	// URL is the node's URL, https://HOST:PORT, which the remote commands
	// call.
	URL string `json:"url"`
	// Token is a write token, which the remote commands send as
	// "Authorization: Bearer <Token>".
	Token string `json:"token"`
	// CACertPEM is the cluster CA certificate, PEM, as ClusterService.Info
	// gave it, whose fingerprint the user confirmed.
	CACertPEM string `json:"ca_cert_pem"`
}

// The saved login's place, and its modes: its user's alone.
const (
	configDirName  = "homestead"
	configFileName = "client.json"
	configDirMode  = 0o700
	configFileMode = 0o600
)

// errNoConfigDir is the error of a command that needs the saved login, run
// with no config directory, Env.ConfigDir empty: os.UserConfigDir names none
// without $HOME, or on Linux with a relative $XDG_CONFIG_HOME.
var errNoConfigDir = errors.New("this user has no config directory, where homestead login keeps its token: set $HOME, or on Linux an absolute $XDG_CONFIG_HOME")

// configPath returns the path of the saved login in configDir, the user's
// config directory.
func configPath(configDir string) (string, error) {
	if configDir == "" {
		return "", errNoConfigDir
	}
	return filepath.Join(configDir, configDirName, configFileName), nil
}

// saveConfig saves cfg as the login in configDir, in place of any saved
// before: in a file of mode 0600, in a directory it makes with mode 0700,
// which replaces the earlier file at once, never leaving half of one.
func saveConfig(configDir string, cfg ClientConfig) (path string, err error) {
	path, err = configPath(configDir)
	if err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode the login: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return "", fmt.Errorf("make the directory of the login: %w", err)
	}
	f, err := os.CreateTemp(dir, configFileName+".*")
	if err != nil {
		return "", fmt.Errorf("save the login: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	if err := writeConfigFile(f, data); err != nil {
		return "", fmt.Errorf("save the login in %s: %w", f.Name(), err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return "", fmt.Errorf("save the login: %w", err)
	}
	return path, nil
}

// writeConfigFile writes data to f, a new file, gives it configFileMode,
// makes it durable, and closes it.
func writeConfigFile(f *os.File, data []byte) error {
	_, err := f.Write(append(data, '\n'))
	if err == nil {
		err = f.Chmod(configFileMode)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// loadConfig returns the login saved in configDir. None saved is an error
// that says to log in.
func loadConfig(configDir string) (ClientConfig, error) {
	path, err := configPath(configDir)
	if err != nil {
		return ClientConfig{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ClientConfig{}, fmt.Errorf("not logged in to a cluster: run homestead login URL first (%s does not exist)", path)
	}
	if err != nil {
		return ClientConfig{}, fmt.Errorf("read the saved login: %w", err)
	}
	var cfg ClientConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ClientConfig{}, fmt.Errorf("the saved login, %s, is not valid JSON: run homestead login again: %w", path, err)
	}
	for _, field := range []struct{ name, value string }{{"url", cfg.URL}, {"token", cfg.Token}, {"ca_cert_pem", cfg.CACertPEM}} {
		if field.value == "" {
			return ClientConfig{}, fmt.Errorf("the saved login, %s, has no %s: run homestead login again", path, field.name)
		}
	}
	return cfg, nil
}
