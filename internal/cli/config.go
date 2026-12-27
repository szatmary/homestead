package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// clientConfig is the login that homestead login saves, and that every
// remote command uses: which node to call, the token to send it, and the
// cluster CA that the user confirmed, the only CA the remote commands trust
// (spec §5, "How the command-line tool trusts the cluster"); and the token's
// id, by which the next login to the cluster revokes it. It is kept in
// <ConfigDir>/homestead/client.json, which only its user can read, as it
// holds the token.
type clientConfig struct {
	// URL is the node's URL, https://HOST:PORT, which the remote commands
	// call.
	URL string `json:"url"`
	// Token is a write token, which the remote commands send as
	// "Authorization: Bearer <Token>". It and TokenID are empty for a
	// cluster that had no admin password at login, which needs none.
	Token string `json:"token"`
	// TokenID is the token's id, which TokenService.Revoke takes.
	TokenID string `json:"token_id"`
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

// configPath returns the path of the saved login in configDir, the user's
// config directory; when configDir is empty, in the one os.UserConfigDir
// names, whose error says why when it names none.
func configPath(configDir string) (string, error) {
	if configDir == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", fmt.Errorf("find this user's config directory, which holds the saved login: %w", err)
		}
		configDir = dir
	}
	return filepath.Join(configDir, configDirName, configFileName), nil
}

// saveConfig saves cfg as the login in configDir, in place of any saved
// before: in a file of mode 0600, in a directory it makes with mode 0700,
// which replaces the earlier file at once, never leaving half of one.
func saveConfig(configDir string, cfg clientConfig) (path string, err error) {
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
// that says to log in, and wraps os.ErrNotExist.
func loadConfig(configDir string) (clientConfig, error) {
	path, err := configPath(configDir)
	if err != nil {
		return clientConfig{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return clientConfig{}, fmt.Errorf("not logged in to a cluster: run homestead login URL first: %w", err)
	}
	if err != nil {
		return clientConfig{}, fmt.Errorf("read the saved login: %w", err)
	}
	var cfg clientConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return clientConfig{}, fmt.Errorf("the saved login, %s, is not valid JSON: run homestead login again: %w", path, err)
	}
	for _, field := range []struct{ name, value string }{{"url", cfg.URL}, {"ca_cert_pem", cfg.CACertPEM}} {
		if field.value == "" {
			return clientConfig{}, fmt.Errorf("the saved login, %s, has no %s: run homestead login again", path, field.name)
		}
	}
	if (cfg.Token == "") != (cfg.TokenID == "") {
		return clientConfig{}, fmt.Errorf("the saved login, %s, has a token or its id without the other: run homestead login again", path)
	}
	return cfg, nil
}
