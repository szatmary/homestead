package servicesctl

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// tokenFile is the file in the data directory that holds the token: kept
// across the daemon's restarts, so that a daemon started again finds its
// services running, and answering it.
const tokenFile = "services.token"

// loadToken returns the token in dataDir's tokenFile, and makes it first if
// it is missing: 32 random bytes, as hex, in a file of mode 0600. A file
// that holds anything else, or that other accounts may read, is an error.
func loadToken(dataDir string) (string, error) {
	path := filepath.Join(dataDir, tokenFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return makeToken(path)
	}
	if err != nil {
		return "", fmt.Errorf("servicesctl: read the services' token: %w", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("servicesctl: read the services' token: %w", err)
	}
	if mode := fi.Mode().Perm(); mode&0o077 != 0 {
		return "", fmt.Errorf("servicesctl: %s has mode %o, so other accounts may read the token: make it 600 (chmod 600 %s)", path, mode, path)
	}
	token := strings.TrimSpace(string(data))
	if b, err := hex.DecodeString(token); err != nil || len(b) != 32 {
		return "", fmt.Errorf("servicesctl: %s holds no token of 64 hex digits: delete it, and the daemon makes a new one as it starts", path)
	}
	return token, nil
}

// makeToken makes a token, and writes it to the new file at path, mode 0600.
func makeToken(path string) (string, error) {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand)
	token := hex.EncodeToString(b)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("servicesctl: make the services' token: %w", err)
	}
	_, err = f.WriteString(token + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", errors.Join(fmt.Errorf("servicesctl: write the services' token: %w", err), os.Remove(path))
	}
	return token, nil
}
