// Package registry reads which platforms an image is published for, over the
// OCI distribution API, so the placer can tell which nodes can run it.
package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Media types of the manifests a registry may answer with.
const (
	ociIndex           = "application/vnd.oci.image.index.v1+json"
	dockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	ociManifest        = "application/vnd.oci.image.manifest.v1+json"
	dockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
)

// accept lists every manifest media type Platforms understands.
var accept = strings.Join([]string{ociIndex, dockerManifestList, ociManifest, dockerManifest}, ", ")

// maxBody is the most bytes read from any one registry response. Manifests,
// indexes, configuration blobs and token responses are all far smaller.
const maxBody = 4 << 20

// Platform is one build of an image: an operating system, a CPU type and,
// where the image names one, a variant such as "v7".
type Platform struct{ OS, Arch, Variant string }

// Client reads image platforms from registries.
type Client struct {
	// HTTP makes every request.
	HTTP *http.Client
	// Scheme is "https"; tests serve a registry over "http".
	Scheme string
}

// Platforms returns the platforms image is published for. It authenticates
// anonymously when the registry asks for a bearer token. Attestation entries
// (platform unknown/unknown) are left out.
func (c *Client) Platforms(ctx context.Context, image string) ([]Platform, error) {
	if c.Scheme == "" {
		return nil, fmt.Errorf("reading the platforms of %s: the client has no Scheme", image)
	}
	ref, err := parseReference(image)
	if err != nil {
		return nil, err
	}
	platforms, err := c.read(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("reading the platforms of %s: %w", image, err)
	}
	return platforms, nil
}

// read fetches the manifest for ref and turns it into platforms.
func (c *Client) read(ctx context.Context, ref reference) ([]Platform, error) {
	base := fmt.Sprintf("%s://%s/v2/%s", c.Scheme, ref.apiHost, ref.repository)
	s := &session{client: c}
	manifestURL := base + "/manifests/" + ref.tagOrDigest
	body, contentType, err := s.get(ctx, manifestURL, accept)
	if err != nil {
		return nil, err
	}
	// The manifest's media type says what it is: an index, or one manifest.
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, fmt.Errorf("%s has an unreadable Content-Type: %w", manifestURL, err)
	}
	switch mediaType {
	case ociIndex, dockerManifestList:
		return indexPlatforms(body)
	case ociManifest, dockerManifest:
		return c.manifestPlatform(ctx, s, base, body)
	default:
		return nil, fmt.Errorf("the manifest has the unknown media type %q", mediaType)
	}
}

// indexPlatforms lists the platforms of an index or manifest list. It skips
// the unknown/unknown entries that carry attestations, and entries with no
// os or architecture, which the engine cannot select for any platform.
func indexPlatforms(body []byte) ([]Platform, error) {
	var index struct {
		Manifests []struct {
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
	var platforms []Platform
	for _, m := range index.Manifests {
		p := m.Platform
		if p.OS == "" || p.Arch == "" || p.OS == "unknown" || p.Arch == "unknown" {
			continue
		}
		platforms = append(platforms, Platform{p.OS, p.Arch, p.Variant})
	}
	if len(platforms) == 0 {
		return nil, fmt.Errorf("the index lists no platform")
	}
	return platforms, nil
}

// manifestPlatform reads the one platform of a single manifest from its
// configuration blob.
func (c *Client) manifestPlatform(ctx context.Context, s *session, base string, manifest []byte) ([]Platform, error) {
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
	body, _, err := s.get(ctx, base+"/blobs/"+m.Config.Digest, "*/*")
	if err != nil {
		return nil, fmt.Errorf("reading the configuration blob: %w", err)
	}
	var config struct {
		OS      string `json:"os"`
		Arch    string `json:"architecture"`
		Variant string `json:"variant"`
	}
	if err := json.Unmarshal(body, &config); err != nil {
		return nil, fmt.Errorf("decoding the configuration blob: %w", err)
	}
	if config.OS == "" || config.Arch == "" {
		return nil, fmt.Errorf("the configuration blob names no os and architecture")
	}
	return []Platform{{config.OS, config.Arch, config.Variant}}, nil
}

// session makes the requests for one Platforms call, holding the anonymous
// token the registry handed out so later requests reuse it.
type session struct {
	client *Client
	token  string
}

// get fetches rawURL and returns the body and its Content-Type, as the
// registry wrote it. When the registry answers 401 with a bearer challenge,
// it fetches a token and retries once.
func (s *session) get(ctx context.Context, rawURL, accept string) ([]byte, string, error) {
	resp, err := s.do(ctx, rawURL, accept)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusUnauthorized && s.token == "" {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		if s.token, err = s.fetchToken(ctx, challenge); err != nil {
			return nil, "", err
		}
		if resp, err = s.do(ctx, rawURL, accept); err != nil {
			return nil, "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%s answered %s", rawURL, resp.Status)
	}
	body, err := readBounded(resp.Body, rawURL)
	if err != nil {
		return nil, "", err
	}
	return body, resp.Header.Get("Content-Type"), nil
}

// do sends one GET, with the bearer token when there is one.
func (s *session) do(ctx context.Context, rawURL, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	return s.client.HTTP.Do(req)
}

// challengeParam matches one key="value" parameter of a WWW-Authenticate header.
var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// fetchToken answers a bearer challenge by asking its realm for an anonymous token.
func (s *session) fetchToken(ctx context.Context, challenge string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("the registry asked for authentication %q, and only a bearer token is supported", challenge)
	}
	values := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(params, -1) {
		values[m[1]] = m[2]
	}
	realm := values["realm"]
	if realm == "" {
		return "", fmt.Errorf("the bearer challenge %q names no realm", challenge)
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", fmt.Errorf("the token realm %q is not a URL: %w", realm, err)
	}
	q := u.Query()
	for _, k := range []string{"service", "scope"} {
		if v, ok := values[k]; ok {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	resp, err := s.do(ctx, u.String(), "application/json")
	if err != nil {
		return "", fmt.Errorf("asking %s for a token: %w", realm, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %s to the token request", realm, resp.Status)
	}
	body, err := readBounded(resp.Body, realm)
	if err != nil {
		return "", err
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return "", fmt.Errorf("decoding the token response from %s: %w", realm, err)
	}
	switch {
	case t.Token != "":
		return t.Token, nil
	case t.AccessToken != "":
		return t.AccessToken, nil
	}
	return "", fmt.Errorf("the token response from %s carries no token", realm)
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
