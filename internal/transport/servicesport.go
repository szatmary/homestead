package transport

import (
	"bytes"
	"crypto/tls"
	"errors"
	"net/http"
)

// The services' port, on 127.0.0.1 (7444 unless the cluster sets another), is where a node's daemon calls its own
// services container (package services). Every account on the machine can
// reach that port, and another account's process may hold it while the
// container doesn't run, so the daemon makes the certificate the services
// serve the port with, and its client accepts that certificate alone: a
// process that holds the port in their place can't finish the handshake,
// and is sent nothing.

// ErrNotTheServices means that the server on the services' port showed a
// certificate other than the one the daemon made for its services: another
// process holds the port, and the call was not sent.
var ErrNotTheServices = errors.New("transport: the server on the services' port is not this node's services: its certificate is another's")

// ServicesPortClient returns the client with which a daemon calls its
// services' port, over HTTP/2, as every client here: only over https, and
// TLS 1.3 with a hybrid ML-KEM key exchange. It accepts the server that
// shows certDER alone, the DER of the certificate the daemon made for its
// services, and fails every other at the handshake with ErrNotTheServices.
func ServicesPortClient(d Dialer, certDER []byte) *http.Client {
	pinned := bytes.Clone(certDER)
	return newClient(newTransport(d, &tls.Config{
		// The certificate is self-signed, and no name is on it: Go's own
		// check would refuse it, so VerifyConnection compares it with the
		// one pinned instead, on every handshake.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, pinned) {
				return ErrNotTheServices
			}
			return nil
		},
		SessionTicketsDisabled: true,
	}))
}

// ServicesPortTLS returns the TLS configuration of the services' port,
// which shows cert, the certificate their daemon made for them: TLS 1.3
// with a hybrid ML-KEM key exchange, for HTTP/2 alone.
func ServicesPortTLS(cert tls.Certificate) *tls.Config {
	return postQuantum(&tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{"h2"},
		SessionTicketsDisabled: true,
	})
}
