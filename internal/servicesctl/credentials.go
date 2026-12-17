package servicesctl

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/szatmary/homestead/internal/services"
)

// The daemon hands its services two things, which it keeps in files of the
// data directory, mode 0600, and makes as it starts when they are missing:
// kept across its restarts, so that a daemon started again finds its
// services running, and answering it (services/port.go).
const (
	// tokenFile holds the token every call to the services carries.
	tokenFile = "services.token"
	// certFile holds the certificate the services serve their port with,
	// and its key: the daemon's client accepts that certificate alone.
	certFile = "services.pem"
)

// credentials is what the daemon hands its services, as its files hold it.
type credentials struct {
	token   string
	tls     []byte // the port's certificate and its key, PEM
	certDER []byte // the port's certificate, which the daemon's client pins
}

// digest returns the sha256 of c, in hex: the label of the container they
// were handed to (credentialsLabel), so that a container handed others, as
// before a file was made anew, is replaced.
func (c credentials) digest() string {
	h := sha256.New()
	h.Write([]byte(c.token))
	h.Write([]byte{0})
	h.Write(c.tls)
	return hex.EncodeToString(h.Sum(nil))
}

// loadCredentials returns the credentials in dataDir's files, and makes
// each first if it is missing, at now.
func loadCredentials(dataDir string, now time.Time) (credentials, error) {
	token, err := loadFile(filepath.Join(dataDir, tokenFile), "the token", makeToken, checkToken)
	if err != nil {
		return credentials{}, err
	}
	makeCert := func() ([]byte, error) { return services.MakePortCertificate(now) }
	checkCert := func(data []byte) error {
		if _, err := services.ParsePortCertificate(data); err != nil {
			return fmt.Errorf("no certificate and key of the services' port (%w)", err)
		}
		return nil
	}
	tls, err := loadFile(filepath.Join(dataDir, certFile), "the port's key", makeCert, checkCert)
	if err != nil {
		return credentials{}, err
	}
	cert, err := services.ParsePortCertificate(tls) // checkCert parsed it
	if err != nil {
		return credentials{}, err
	}
	return credentials{token: strings.TrimSpace(string(token)), tls: tls, certDER: cert.Certificate[0]}, nil
}

// makeToken makes a token: 32 random bytes, as hex, and a newline.
func makeToken() ([]byte, error) {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand)
	return []byte(hex.EncodeToString(b) + "\n"), nil
}

// checkToken returns nil if data is a token, as makeToken makes one.
func checkToken(data []byte) error {
	if b, err := hex.DecodeString(strings.TrimSpace(string(data))); err != nil || len(b) != 32 {
		return errors.New("no token of 64 hex digits")
	}
	return nil
}

// loadFile returns the content of the file at path, which holds what
// secret names, and makes it first if it is missing: a new file of mode
// 0600, holding what made returns. A file that other accounts may read is
// an error, as is one whose content check refuses.
func loadFile(path, secret string, made func() ([]byte, error), check func([]byte) error) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return makeFile(path, made)
	}
	if err != nil {
		return nil, fmt.Errorf("servicesctl: read %s: %w", path, err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("servicesctl: read %s: %w", path, err)
	}
	if mode := fi.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf("servicesctl: %s has mode %o, so other accounts may read %s: make it 600 (chmod 600 %s)", path, mode, secret, path)
	}
	if err := check(data); err != nil {
		return nil, fmt.Errorf("servicesctl: %s holds %v: delete it, and the daemon makes a new one as it starts", path, err)
	}
	return data, nil
}

// makeFile writes what made returns to the new file at path, mode 0600,
// and returns it.
func makeFile(path string, made func() ([]byte, error)) ([]byte, error) {
	data, err := made()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("servicesctl: make %s: %w", path, err)
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("servicesctl: write %s: %w", path, err), os.Remove(path))
	}
	return data, nil
}
