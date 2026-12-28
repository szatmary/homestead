// Package servicesctl is the daemon's side of the services container (spec
// §5.1, §5.2): on a leader-eligible node, the daemon runs one container,
// homestead-services, made from its own binary, running `homestead
// services` (package services), and calls it on a port of 127.0.0.1
// (7444 unless the cluster sets another), over TLS with the certificate it made for it, and with a token. It drives the
// container with the podman command, on Linux and on a Mac alike, where
// Podman runs it in a Linux VM of the account's own.
//
// The files split it:
//   - supervisor.go: the Supervisor, which makes the container, keeps it
//     running, and removes it;
//   - image.go: the image, made of the binary, and its tag;
//   - credentials.go: the token every call to the services carries, and
//     the certificate of their port;
//   - failure.go: running podman (podmancmd), and what a failure says;
//   - lastlines.go: the services' last log lines, which the daemon's log
//     gets when they fail;
//   - machine_darwin.go, machine_other.go: Podman's machine on a Mac, and
//     what stands in for it elsewhere;
//   - check.go: the Doctor's Services row.
package servicesctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pbconnect "github.com/szatmary/homestead/gen/homestead/v1/homesteadv1connect"
	"github.com/szatmary/homestead/internal/nodefiles"
	"github.com/szatmary/homestead/internal/podmancmd"
	"github.com/szatmary/homestead/internal/services"
	"github.com/szatmary/homestead/internal/transport"
	"github.com/szatmary/homestead/internal/workload"
)

const (
	// containerName names the services' container, and volumeName the
	// named volume that holds their data, which outlasts the container.
	containerName = "homestead-services"
	volumeName    = "homestead-services"
	// credentialsLabel is the container's label that holds the digest of
	// the credentials it was handed (credentials.digest).
	credentialsLabel = "homestead.credentials"
	// stopSeconds is how long podman waits for the services to stop, as it
	// stops their container to replace or remove it, before it kills them:
	// above their own bound, the file calls running (10 s), the notices of
	// which ran (45 s), a copy in charge's drain of its streams (30 s), a
	// hold of its calls (2 s), and the calls' grace (5 s), so that they
	// close their copies clean, and the next start needs no catch-up. That
	// bound covers the shutdown steps, not a file call stuck in the file
	// system.
	stopSeconds = "120"
	// portLabel is the container's label that holds the port of the
	// machine's 127.0.0.1 that it publishes the services on.
	portLabel = "homestead.port"
	// servicesURL is the daemon's URL of the services, which names no port:
	// its client dials the one they are published on (portDialer).
	servicesURL = "https://homestead-services"
)

// containerPort is the port the services listen on in their container.
var containerPort = strconv.Itoa(transport.DefaultServicesPort)

// portDialer dials, for whatever address, the port of 127.0.0.1 that port
// holds.
type portDialer struct {
	port *atomic.Uint32
	next transport.Dialer
}

func (d portDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	return d.next.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(d.port.Load()), 10)))
}

// Supervisor makes the services' container on this node, keeps it running
// with the image of the binary it imports, and removes it.
type Supervisor struct {
	dataDir string
	binary  string // the binary the image is made of
	run     podmancmd.Runner
	log     *slog.Logger
	creds   credentials
	http    *http.Client // calls the services' port with the token (services.PortClient)
	client  pbconnect.ServicesServiceClient
	now     func() time.Time
	// port is the port of 127.0.0.1 the services are published on
	// (SetPort).
	port *atomic.Uint32

	mu        sync.Mutex
	tag       string    // the binary's image tag, once read
	lastStart time.Time // of the container: its last run or start
	failure   error     // why the last Ensure failed; nil if it worked
	// stopLogged says the services' last lines were copied into the
	// daemon's log since the container last ran (noteStopped); silence is
	// what the Services row said as they were copied since the services
	// last answered (noteSilent), "" for nothing.
	stopLogged bool
	silence    string
}

// New returns the Supervisor of the services of the node whose data
// directory is dataDir, whose image is made of binary: on Linux the
// daemon's own, on a Mac the Linux binary beside it, which the container
// runs in Podman's machine. It reads the token and the port's certificate
// from dataDir, and makes each first if it is missing (loadCredentials). run
// runs podman: podmancmd.New's, but in tests.
func New(dataDir, binary string, run podmancmd.Runner, log *slog.Logger) (*Supervisor, error) {
	creds, err := loadCredentials(dataDir, time.Now())
	if err != nil {
		return nil, err
	}
	port := &atomic.Uint32{}
	port.Store(transport.DefaultServicesPort)
	portClient := services.PortClient(creds.token, creds.certDER, portDialer{port: port, next: &net.Dialer{}})
	return &Supervisor{
		port:    port,
		dataDir: dataDir,
		binary:  binary,
		run:     run,
		log:     log,
		creds:   creds,
		http:    portClient,
		client:  pbconnect.NewServicesServiceClient(connect.NewClient(connecthttp.NewTransport(portClient, servicesURL))),
		now:     time.Now,
	}, nil
}

// URL returns the services' URL, the same whatever their port: the client
// HTTP returns dials it.
func (s *Supervisor) URL() string { return servicesURL }

// SetPort says which port of 127.0.0.1 the container publishes the services
// on: the client dials it from then on, and the next Ensure replaces a
// container that publishes another.
func (s *Supervisor) SetPort(port uint32) { s.port.Store(port) }

// publishedPort is the port SetPort keeps, in words.
func (s *Supervisor) publishedPort() string { return strconv.FormatUint(uint64(s.port.Load()), 10) }

// HTTP returns the client of the services' port, which sends the token
// with every call, over HTTP/2 and TLS, to the server that shows the
// port's certificate alone (services.PortClient): the daemon calls the
// services' MirrorService and ShareService for other nodes with it.
func (s *Supervisor) HTTP() *http.Client { return s.http }

// Token returns the token, which the services' calls to the daemon carry.
func (s *Supervisor) Token() string { return s.creds.token }

// Ensure has the services run. It reads the binary's tag first; on a Mac,
// it then makes Podman's machine if there is none, and starts it if it is
// stopped. A container that runs this tag's image, handed the token and
// the certificate the daemon holds (credentialsLabel), and published on the
// port SetPort names (portLabel), is left running: it
// never stops the container, and that costs one podman call, past a Mac's
// look at its machine. One of this image and these credentials that
// stopped is started again, at most once a workload.StartLimit. Otherwise
// it imports the image if podman has not got it, replaces a container of
// another image, handed other credentials, or published on another port, or runs one where there is
// none, and removes the images of the services' older builds. Each run,
// replacement, start and removal is logged at Info. Why it failed is the
// Doctor's row until an Ensure works (Check).
func (s *Supervisor) Ensure(ctx context.Context) error {
	err := s.ensure(ctx)
	s.mu.Lock()
	s.failure = err
	s.mu.Unlock()
	return err
}

func (s *Supervisor) ensure(ctx context.Context) error {
	tag, err := s.imageTag()
	if err != nil {
		return err
	}
	if err := s.ensureMachine(ctx); err != nil {
		return err
	}
	image, digest, port := imageOf(tag), s.creds.digest(), s.publishedPort()
	c, exists, err := s.container(ctx)
	current := exists && c.image == image && c.credentials == digest && c.port == port
	switch {
	case err != nil:
		return err
	case current && c.status == "running":
		s.noteRunning()
		return nil
	case current:
		s.noteStopped(ctx, c.status)
		return s.start(ctx, image)
	}
	if err := s.ensureImage(ctx, image); err != nil {
		return err
	}
	if c.status == "running" {
		// Its log goes with it: what the services said as they stopped is
		// read first. The stop is for that alone: the removal stops the
		// container too, and says why if it can't.
		if _, err := s.podman(ctx, "stop the container of another image", nil, nil, "stop", "--time="+stopSeconds, containerName); err != nil {
			s.log.Warn("the services container didn't stop, to be replaced: it is removed without its last log lines", "err", err)
		} else {
			s.copyLog(ctx, "was stopped, to be replaced")
		}
	}
	if exists {
		if _, err := s.podman(ctx, "remove the container of another image", nil, nil, "rm", "--force", "--time="+stopSeconds, "--ignore", containerName); err != nil {
			return err
		}
	}
	if err := s.runContainer(ctx, image, port); err != nil {
		return err
	}
	s.noteRunning()
	switch {
	case exists && c.image == image:
		s.log.Info("replaced the services container: it had another token, certificate or port", "image", image, "port", port)
	case exists:
		s.log.Info("replaced the services container", "image", image, "was", c.image)
	default:
		s.log.Info("ran the services container", "image", image)
	}
	return s.removeOldImages(ctx, image)
}

// imageTag returns the tag of the binary's image, which it reads once.
func (s *Supervisor) imageTag() (string, error) {
	s.mu.Lock()
	tag := s.tag
	s.mu.Unlock()
	if tag != "" {
		return tag, nil
	}
	tag, err := ImageTag(s.binary)
	if err != nil {
		return "", s.binaryFailure(err)
	}
	s.mu.Lock()
	s.tag = tag
	s.mu.Unlock()
	return tag, nil
}

// binaryFailure is err, of a read of the binary that the image is made of,
// which the Services row says as the binary missing, or unreadable.
func (s *Supervisor) binaryFailure(err error) error {
	found := filepath.Base(s.binary) + " unreadable"
	if errors.Is(err, fs.ErrNotExist) {
		found = filepath.Base(s.binary) + " missing"
	}
	return fail(found, fmt.Errorf("servicesctl: read the binary that the services' image is made of: %w", err))
}

// ensureImage imports image from the binary unless podman has it: podman
// image exists exits 1 if it has not. Any other failure of it is an error,
// and nothing is imported.
func (s *Supervisor) ensureImage(ctx context.Context, image string) error {
	_, err := s.podman(ctx, "look for the image", nil, nil, "image", "exists", image)
	switch {
	case err == nil:
		return nil
	case !podmancmd.ExitedWith(err, 1):
		return err
	}
	archive, err := imageArchive(s.binary)
	if err != nil {
		return s.binaryFailure(err)
	}
	defer archive.Close()
	_, err = s.podman(ctx, "import the image", nil, archive, "import", "--change", `ENTRYPOINT ["/homestead"]`, "-", image)
	return err
}

// unexpectedOutput is what the Services row says of an answer of podman's
// that the supervisor cannot read.
const unexpectedOutput = "unexpected podman output"

// inspected is the services' container, as podman inspects it.
type inspected struct {
	status      string // as podman says it: "running", "exited", or another
	image       string
	credentials string // its credentialsLabel: "" for none
	port        string // its portLabel: "" for none
}

// inspectFormat is the format of podman's inspect of the services'
// container: its status, its image, its credentialsLabel, after
// "credentials=", and its portLabel, after "port=", which an empty label
// leaves alone.
const inspectFormat = `{{.State.Status}} {{.ImageName}} credentials={{index .Config.Labels "` + credentialsLabel + `"}} port={{index .Config.Labels "` + portLabel + `"}}`

// container returns the services' container, as podman inspects it, if it
// exists: if it does not, podman says there is no such container. Any
// other failure of the inspect is an error, as is an answer that is not
// the status, the image and the labels.
func (s *Supervisor) container(ctx context.Context) (c inspected, exists bool, err error) {
	out, err := s.podman(ctx, "inspect the container", nil, nil, "container", "inspect", "--format", inspectFormat, containerName)
	switch {
	case err != nil && strings.Contains(string(out), "no such container"):
		return inspected{}, false, nil
	case err != nil:
		return inspected{}, false, err
	}
	f := strings.Fields(podmancmd.FinalLine(out))
	if len(f) != 4 || !strings.HasPrefix(f[2], "credentials=") || !strings.HasPrefix(f[3], "port=") {
		return inspected{}, false, fail(unexpectedOutput, fmt.Errorf("servicesctl: podman container inspect said %q, not the container's status, image and labels", podmancmd.FinalLine(out)))
	}
	return inspected{status: f[0], image: f[1], credentials: strings.TrimPrefix(f[2], "credentials="), port: strings.TrimPrefix(f[3], "port=")}, true, nil
}

// start starts the services' container, of image, which stopped: at most
// once a workload.StartLimit.
func (s *Supervisor) start(ctx context.Context, image string) error {
	if !s.mayStart() {
		return nil
	}
	s.started()
	if _, err := s.podman(ctx, "start the container", nil, nil, "start", containerName); err != nil {
		return err
	}
	s.noteRunning()
	s.log.Info("started the services container", "image", image)
	return nil
}

// removeOldImages removes every image of the services' but image, which
// the container runs: those of the builds it ran before, which each
// replacement leaves behind. podman may write warnings before its list, as
// before any answer: the images are the lines that name imageRepo, and
// image must be one of them.
func (s *Supervisor) removeOldImages(ctx context.Context, image string) error {
	out, err := s.podman(ctx, "list the services' images", nil, nil, "image", "ls", "--noheading", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference="+imageRepo)
	if err != nil {
		return err
	}
	listed := false
	var old []string
	for line := range strings.Lines(string(out)) {
		switch ref := strings.TrimSpace(line); {
		case ref == image:
			listed = true
		case strings.HasPrefix(ref, imageRepo+":"):
			old = append(old, ref)
		}
	}
	if !listed {
		return fail(unexpectedOutput, fmt.Errorf("servicesctl: podman image ls did not list %s, which the container runs: it said %q", image, out))
	}
	if len(old) == 0 {
		return nil
	}
	if _, err := s.podman(ctx, "remove the services' old images", nil, nil, append([]string{"image", "rm"}, old...)...); err != nil {
		return err
	}
	s.log.Info("removed the services' old images", "images", old)
	return nil
}

// runContainer runs the services' container of image: as its own user
// namespace, with its volume, its log kept as a workload's, its port on
// 127.0.0.1 alone, at port, and the token,
// the port's certificate and key, and the cluster CA certificate in the
// environment, which podman hands it: never in an argument, which every
// account on the machine may read. Its label holds the digest of the token
// and the certificate (credentialsLabel), and another the port
// (portLabel). The image is never pulled: it is
// the node's own.
func (s *Supervisor) runContainer(ctx context.Context, image, port string) error {
	ca, err := os.ReadFile(nodefiles.CACertPath(s.dataDir))
	if err != nil {
		return fail("cluster CA unreadable", fmt.Errorf("servicesctl: read the cluster CA certificate for the services: %w", err))
	}
	env := []string{
		"HOMESTEAD_SERVICES_TOKEN=" + s.creds.token,
		"HOMESTEAD_SERVICES_TLS=" + string(s.creds.tls),
		"HOMESTEAD_CLUSTER_CA=" + string(ca),
	}
	s.started()
	_, err = s.podman(ctx, "run the container", env, nil, "run", "-d", "--name", containerName,
		"--userns=auto", "--pull=never",
		"--label", credentialsLabel+"="+s.creds.digest(),
		"--label", portLabel+"="+port,
		"--log-driver=k8s-file", "--log-opt=max-size="+logMaxSize,
		"--stop-timeout="+stopSeconds,
		"-p", "127.0.0.1:"+port+":"+containerPort,
		"-v", volumeName+":/data:U",
		"--env", "HOMESTEAD_SERVICES_TOKEN", "--env", "HOMESTEAD_SERVICES_TLS", "--env", "HOMESTEAD_CLUSTER_CA",
		image, "services", "--data-dir", "/data", "--listen", ":"+containerPort)
	return err
}

// mayStart reports whether the container may be started now: a
// workload.StartLimit or more after its last run or start.
func (s *Supervisor) mayStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastStart.IsZero() || s.now().Sub(s.lastStart) >= workload.StartLimit
}

// started records a run or start of the container, now.
func (s *Supervisor) started() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastStart = s.now()
}

// Remove removes the services' container, and unless keepVolume is set,
// its volume, with the services' data; on a Mac, it then stops the
// machine, which runs nothing else (stopMachine). Where no Podman is
// installed, or on a Mac no machine holds it (machineHolds), there is
// nothing to remove. The services get stopSeconds to stop, unless their
// data goes with them: then they are killed at once.
func (s *Supervisor) Remove(ctx context.Context, keepVolume bool) error {
	err := s.remove(ctx, keepVolume)
	if errors.Is(err, podmancmd.ErrNotInstalled) {
		return nil
	}
	return err
}

func (s *Supervisor) remove(ctx context.Context, keepVolume bool) error {
	holds, err := s.machineHolds(ctx, keepVolume)
	if err != nil || !holds {
		return err
	}
	if err := s.removeContainer(ctx, keepVolume); err != nil {
		return err
	}
	return s.stopMachine(ctx)
}

// removeContainer removes the services' container, and unless keepVolume
// is set, its volume.
func (s *Supervisor) removeContainer(ctx context.Context, keepVolume bool) error {
	stop := stopSeconds
	if !keepVolume {
		stop = "0"
	}
	if _, err := s.podman(ctx, "remove the container", nil, nil, "rm", "--force", "--time="+stop, "--ignore", containerName); err != nil {
		return err
	}
	if keepVolume {
		return nil
	}
	out, err := s.podman(ctx, "list the volumes", nil, nil, "volume", "ls", "--quiet")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(string(out)), volumeName) {
		return nil
	}
	_, err = s.podman(ctx, "remove the volume", nil, nil, "volume", "rm", volumeName)
	return err
}
