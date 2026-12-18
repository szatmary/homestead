package services

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/szatmary/homestead/internal/transport"
)

// The services' port answers every account on the machine, and while the
// container doesn't run, another account's process may hold it. So the
// daemon makes two things it keeps, and hands the container both:
//   - a certificate, with its key, which the services serve the port with,
//     over TLS: the daemon's client accepts that certificate alone
//     (PortClient), so a process that holds the port in their place is sent
//     nothing, the token included;
//   - a token, which every call to the services carries, and every call of
//     theirs to the daemon: the services answer no call without it
//     (requireToken, requireTokenHTTP).

// TokenHeader is the header every call to the services carries the token
// in: the one the daemon made, and handed the container in
// HOMESTEAD_SERVICES_TOKEN.
const TokenHeader = "Homestead-Services-Token"

// noToken is the refusal of a call that carries no token, or the wrong one.
const noToken = "services: the call carries no token, or the wrong one"

// requireToken refuses every call that does not carry token in TokenHeader,
// as Unauthenticated: the services' port answers every account on the
// machine, and only the daemon holds the token.
func requireToken(token string) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			info, ok := connect.CallInfoForServerContext(ctx)
			if !ok {
				return errors.New("services: the call has no call information to read its token from")
			}
			if !isToken(info.RequestHeader().Get(TokenHeader), token) {
				return connect.NewError(connect.CodeUnauthenticated, noToken)
			}
			return next(ctx, spec, stream)
		}
	}
}

// requireTokenHTTP is requireToken for a handler that isn't Connect's, which
// no interceptor covers: it answers 401 to every call that does not carry
// token in TokenHeader, and serves the others with next.
func requireTokenHTTP(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isToken(r.Header.Get(TokenHeader), token) {
			http.Error(w, noToken, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isToken reports whether sent is token, compared in constant time, so that
// how long the check takes tells nothing of the token.
func isToken(sent, token string) bool {
	return subtle.ConstantTimeCompare([]byte(sent), []byte(token)) == 1
}

// PEM block types of the port's certificate and its key.
const (
	pemCertificate = "CERTIFICATE"
	pemPrivateKey  = "PRIVATE KEY"
)

// MakePortCertificate makes the certificate the services serve their port
// with, and its key, and returns them as PEM: the certificate, then the
// key, in PKCS#8. The key is ECDSA P-256; the certificate is self-signed,
// and its dates are no limit: the daemon pins the certificate itself
// (PortClient), and checks no dates.
func MakePortCertificate(now time.Time) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("services: make the port's key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("services: make the port certificate's serial number: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Homestead services"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(100, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, fmt.Errorf("services: sign the port's certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("services: encode the port's key: %w", err)
	}
	out := pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der})
	return append(out, pem.EncodeToMemory(&pem.Block{Type: pemPrivateKey, Bytes: keyDER})...), nil
}

// ParsePortCertificate returns the certificate and key in data, as
// MakePortCertificate makes them: one certificate, and its key.
func ParsePortCertificate(data []byte) (tls.Certificate, error) {
	cert, err := tls.X509KeyPair(data, data)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("services: the port's certificate and key: %w", err)
	}
	if len(cert.Certificate) != 1 {
		return tls.Certificate{}, fmt.Errorf("services: the port's certificate and key hold %d certificates, want 1", len(cert.Certificate))
	}
	return cert, nil
}

// PortClient returns the client of the services' port that their daemon
// calls them with, which dials through d: over HTTP/2 and TLS, accepting
// the server that shows certDER alone, the DER of the port's certificate
// (transport.ServicesPortClient), and sending token with every call. A
// call to another server on the port fails with transport.ErrNotTheServices,
// and sends it nothing.
func PortClient(token string, certDER []byte, d transport.Dialer) *http.Client {
	pinned := transport.ServicesPortClient(d, certDER)
	return &http.Client{Transport: withToken{token: token, next: pinned.Transport}}
}

// withToken is a RoundTripper that sends token with each call, in
// TokenHeader, through next.
type withToken struct {
	token string
	next  http.RoundTripper
}

func (t withToken) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(TokenHeader, t.token)
	return t.next.RoundTrip(req)
}
