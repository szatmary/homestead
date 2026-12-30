// Package registry reads images from their registries over the OCI
// distribution API: which platforms an image is published for, so the placer
// can tell which nodes can run it, the folders it names as its volumes, which
// a new container of it would keep, and the digest a tag names now, and that
// image's version, which say whether there is an update.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Media types of the manifests a registry may answer with, which are also
// those the cluster's own registry (ociregistry) takes.
const (
	OCIIndex           = "application/vnd.oci.image.index.v1+json"
	DockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	OCIManifest        = "application/vnd.oci.image.manifest.v1+json"
	DockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
)

// AcceptManifests lists every manifest media type the client understands,
// as an Accept header.
var AcceptManifests = strings.Join([]string{OCIIndex, DockerManifestList, OCIManifest, DockerManifest}, ", ")

// maxBody is the most bytes read from any one registry response. Manifests,
// indexes, configuration blobs and token responses are all far smaller.
const maxBody = 4 << 20

// LoopbackAddr returns where each node's daemon serves the cluster's
// registry to that node alone, for pulls, at port: plain HTTP on loopback,
// which a Podman built with any Go can reach, and which asks for no login.
func LoopbackAddr(port uint32) string {
	return net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(port), 10))
}

// Client reads images from their registries.
type Client struct {
	// HTTP makes every request.
	HTTP *http.Client
	// Scheme is "https"; tests serve a registry over "http".
	Scheme string
	// Log, when set, records the cause of a transport failure, which the error
	// the caller gets leaves out: it may hold an IP, a DNS server or a node's
	// address, and belongs only in the node's own log.
	Log *slog.Logger
}

// repository is where one image's manifests and blobs are in its registry,
// and the session that reads them.
type repository struct {
	s *session
	// base is the repository's URL in the registry API.
	base string
}

// readImage reads what of image with read, in a session of its own, from
// the manifest image names, and names both in its error.
func readImage[T any](ctx context.Context, c *Client, image, what string, read func(context.Context, repository, string) (T, error)) (T, error) {
	var zero T
	ref, err := parseReference(image)
	if err != nil {
		return zero, err
	}
	base, err := c.baseOf(ref)
	if err != nil {
		return zero, fmt.Errorf("reading the %s of %s: %w", what, image, err)
	}
	r := repository{s: &session{client: c}, base: base + "/v2/" + ref.repository}
	v, err := read(ctx, r, ref.tagOrDigest)
	if err != nil {
		return zero, fmt.Errorf("reading the %s of %s: %w", what, image, err)
	}
	return v, nil
}

// baseOf returns the URL of the registry that ref names: its host, by
// Scheme.
func (c *Client) baseOf(ref reference) (string, error) {
	if c.Scheme == "" {
		return "", errors.New("the client has no Scheme")
	}
	return c.Scheme + "://" + ref.apiHost, nil
}

// manifest fetches the manifest tagOrDigest names: an index, as index says,
// or one image's manifest.
func (r repository) manifest(ctx context.Context, tagOrDigest string) (body []byte, index bool, err error) {
	manifestURL := r.base + "/manifests/" + tagOrDigest
	body, contentType, err := r.s.get(ctx, manifestURL, AcceptManifests)
	if err != nil {
		return nil, false, err
	}
	// The manifest's media type says what it is: an index, or one manifest.
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, false, fmt.Errorf("%s has an unreadable Content-Type: %w", manifestURL, err)
	}
	switch mediaType {
	case OCIIndex, DockerManifestList:
		return body, true, nil
	case OCIManifest, DockerManifest:
		return body, false, nil
	}
	return nil, false, fmt.Errorf("the manifest has the unknown media type %q", mediaType)
}

// indexEntry is one image an index lists, and the platform it is built for.
type indexEntry struct {
	platform Platform
	digest   string
}

// indexEntries lists the images of an index or manifest list. It skips the
// unknown/unknown entries that carry attestations, and entries with no os or
// architecture, which the engine cannot select for any platform.
func indexEntries(body []byte) ([]indexEntry, error) {
	var index struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS      string `json:"os"`
				Arch    string `json:"architecture"`
				Variant string `json:"variant"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(body, &index); err != nil {
		return nil, fmt.Errorf("decoding the index: %w", err)
	}
	var entries []indexEntry
	for _, m := range index.Manifests {
		p := m.Platform
		if p.OS == "" || p.Arch == "" || p.OS == "unknown" || p.Arch == "unknown" {
			continue
		}
		entries = append(entries, indexEntry{Platform{p.OS, p.Arch, p.Variant}, m.Digest})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("the index lists no platform")
	}
	return entries, nil
}

// firstConfig fetches the configuration blob of the image whose manifest
// tagOrDigest names, or, of an index, of the first image it lists.
func (r repository) firstConfig(ctx context.Context, tagOrDigest string) ([]byte, error) {
	body, index, err := r.manifest(ctx, tagOrDigest)
	if err != nil {
		return nil, err
	}
	if index {
		entries, err := indexEntries(body)
		if err != nil {
			return nil, err
		}
		first := entries[0].digest
		if err := checkDigest(first); err != nil {
			return nil, fmt.Errorf("the index's first image: %w", err)
		}
		if body, index, err = r.manifest(ctx, first); err != nil {
			return nil, err
		}
		if index {
			return nil, fmt.Errorf("the index's first image, %s, is an index itself", first)
		}
	}
	return r.config(ctx, body)
}

// config fetches the configuration blob of an image, which its manifest
// names.
func (r repository) config(ctx context.Context, manifest []byte) ([]byte, error) {
	var m struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, fmt.Errorf("decoding the manifest: %w", err)
	}
	if m.Config.Digest == "" {
		return nil, fmt.Errorf("the manifest names no configuration blob")
	}
	if err := checkDigest(m.Config.Digest); err != nil {
		return nil, fmt.Errorf("the manifest's configuration blob: %w", err)
	}
	// The blob's Content-Type is not read: the manifest says what the blob is.
	body, _, err := r.s.get(ctx, r.base+"/blobs/"+m.Config.Digest, "*/*")
	if err != nil {
		return nil, fmt.Errorf("reading the configuration blob: %w", err)
	}
	return body, nil
}

// session makes the requests of one read of an image, holding the anonymous
// token the registry handed out so later requests reuse it.
type session struct {
	client *Client
	token  string
}

// get fetches rawURL and returns the body and its Content-Type, as the
// registry wrote it.
func (s *session) get(ctx context.Context, rawURL, accept string) ([]byte, string, error) {
	resp, err := s.ask(ctx, http.MethodGet, rawURL, accept)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := readBounded(resp.Body, rawURL)
	if err != nil {
		return nil, "", err
	}
	return body, resp.Header.Get("Content-Type"), nil
}

// ErrNotFound is in the error of a read of an image that its registry doesn't
// have.
var ErrNotFound = errors.New("the registry has no such image")

// ask sends a request and returns the answer, which is 200 OK: any other is
// an error, a 404 one that wraps ErrNotFound. When the registry answers 401
// with a bearer challenge, it fetches a token and retries once. The caller
// closes the answer's body.
func (s *session) ask(ctx context.Context, method, rawURL, accept string) (*http.Response, error) {
	resp, err := s.do(ctx, method, rawURL, accept)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && s.token == "" {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		if s.token, err = s.fetchToken(ctx, challenge); err != nil {
			return nil, err
		}
		if resp, err = s.do(ctx, method, rawURL, accept); err != nil {
			return nil, err
		}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp, nil
	case http.StatusNotFound:
		err = fmt.Errorf("%s answered %s: %w", rawURL, resp.Status, ErrNotFound)
	default:
		err = fmt.Errorf("%s answered %s", rawURL, resp.Status)
	}
	resp.Body.Close()
	return nil, err
}

// do sends one request, with the bearer token when there is one. A transport
// failure is turned into transportError's, which names the host asked and a
// short reason, no URL and no cause: a registry may redirect to a URL whose
// query is a credential, and a dial or lookup error can hold an IP, a DNS
// server or a node's address, none of which belongs in an error a read token
// is shown.
func (s *session) do(ctx context.Context, method, rawURL, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.client.HTTP.Do(req)
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = s.client.transportError(req.URL.Host, u)
	}
	return resp, err
}

// transportError returns the error a transport failure gives the caller: the
// host asked, and a short reason. The cause, which may give an IP, a DNS
// server or a node's address away, is logged, not returned. A read the caller
// stopped is no failure: its error wraps context.Canceled, and is not logged.
func (c *Client) transportError(host string, cause *url.Error) error {
	if errors.Is(cause.Err, context.Canceled) {
		return fmt.Errorf("%s: %w", host, context.Canceled)
	}
	reason := "no answer"
	switch {
	case strings.Contains(cause.Err.Error(), "Location header"):
		// http.Client quotes a Location it can't read, in an error of no type.
		reason = "it redirected to no valid URL"
	case isTimeout(cause.Err):
		reason = "timed out"
	}
	if c.Log != nil {
		c.Log.Info("a registry read failed", "host", host, "reason", reason, "cause", cause)
	}
	return fmt.Errorf("%s: %s", host, reason)
}

// isTimeout reports whether err is a deadline or a network timeout.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// challengeParam matches one key="value" parameter of a WWW-Authenticate header.
var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// fetchToken answers a bearer challenge by asking its realm for an anonymous
// token. Its errors leave out the realm's query, as do's do.
func (s *session) fetchToken(ctx context.Context, challenge string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("the registry asked for authentication by %q, and only a bearer token is supported", scheme)
	}
	values := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(params, -1) {
		values[m[1]] = m[2]
	}
	realm := values["realm"]
	if realm == "" {
		return "", errors.New("the bearer challenge names no realm")
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", errors.New("the token realm is not a URL")
	}
	from := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
	q := u.Query()
	for _, k := range []string{"service", "scope"} {
		if v, ok := values[k]; ok {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	resp, err := s.do(ctx, http.MethodGet, u.String(), "application/json")
	if err != nil {
		return "", fmt.Errorf("asking %s for a token: %w", from, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %s to the token request", from, resp.Status)
	}
	body, err := readBounded(resp.Body, from)
	if err != nil {
		return "", err
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return "", fmt.Errorf("decoding the token response from %s: %w", from, err)
	}
	switch {
	case t.Token != "":
		return t.Token, nil
	case t.AccessToken != "":
		return t.AccessToken, nil
	}
	return "", fmt.Errorf("the token response from %s carries no token", from)
}

// readBounded reads all of r, refusing a body larger than maxBody. what names
// the source in the error.
func readBounded(r io.Reader, what string) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", what, err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("%s is larger than %d bytes", what, maxBody)
	}
	return body, nil
}
