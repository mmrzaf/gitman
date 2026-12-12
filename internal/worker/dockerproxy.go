package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mmrzaf/gitman/internal/config"
)

// childLabel marks a container, network or volume that a run's step created
// through the run's Docker socket. Its value is the run's ID. It is
// deliberately not runLabel: a child has no step receipt, and cleanup of
// step containers records exits that a child does not have.
const childLabel = "gitman.child"

// proxySocketName is the run's Docker socket, in the run's workspace but
// outside the directories mounted into its steps.
const proxySocketName = "docker.sock"

// maxUnixSocketPath is the longest path Linux accepts for a socket: the
// 108-byte sun_path, less its terminating NUL.
const maxUnixSocketPath = 107

// maxProxiedBody bounds a create or update request the proxy rewrites.
// Docker's own specifications are a few kilobytes; a much larger one is
// refused rather than forwarded unchanged.
const maxProxiedBody = 16 << 20

// proxyInspectTimeout bounds the label check before an update is forwarded.
const proxyInspectTimeout = 10 * time.Second

// apiVersion matches the optional version prefix of a Docker API path.
var apiVersion = regexp.MustCompile(`^/v[0-9]+(\.[0-9]+)*/`)

// containerUpdate matches the update endpoint after the version prefix.
var containerUpdate = regexp.MustCompile(`^/containers/([^/]+)/update$`)

// socketProxy is the Docker socket a run's non-deploy steps get instead of
// the daemon's. Everything passes through to the daemon unchanged except
// what creates or resizes a container or creates a network or volume:
// those are labelled with the run, and a container's memory, CPU and process limits
// are lowered to the step's. A nested container that mounts the daemon's
// socket gets this one instead, so its own children are the run's too.
//
// It bounds resources and attributes children; it is not an isolation
// boundary. A step with Docker access is root on the host and can reach
// the daemon in other ways, such as by mounting /run itself.
type socketProxy struct {
	// path is where the socket is, the same path on the host and in the
	// worker's own container.
	path      string
	runID     string
	instance  string
	resources config.Resources
	// daemonSockets are the host paths a bind mount names when it means
	// the daemon's own socket.
	daemonSockets []string
	transport     *http.Transport
	proxy         *httputil.ReverseProxy
	server        *http.Server
	listener      net.Listener
	served        chan struct{}
	log           *slog.Logger
}

// newSocketProxy listens on path and forwards to the daemon's socket at
// upstream. hostSocket is the daemon's socket on the host, the path steps
// would otherwise mount. The socket is reachable by any user inside a step
// container, as the daemon's own is to its group; on the host it sits in
// the worker's private workspace directory.
func newSocketProxy(path, upstream, hostSocket, runID, instance string, resources config.Resources, log *slog.Logger) (*socketProxy, error) {
	if len(path) > maxUnixSocketPath {
		return nil, fmt.Errorf("the run's Docker socket path %s is %d bytes, longer than the %d a socket path may have; use a shorter data directory", path, len(path), maxUnixSocketPath)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("clear the run's Docker socket: %w", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on the run's Docker socket: %w", err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("open the run's Docker socket to the step's user: %w", err)
	}
	p := &socketProxy{
		path:          path,
		runID:         runID,
		instance:      instance,
		resources:     resources.WithDefaults(),
		daemonSockets: daemonSocketPaths(hostSocket),
		listener:      listener,
		served:        make(chan struct{}),
		log:           log,
	}
	p.transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", upstream)
		},
		DisableCompression: true,
		MaxIdleConns:       8,
		IdleConnTimeout:    30 * time.Second,
	}
	p.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = "docker"
			r.Out.Host = r.In.Host
		},
		Transport: p.transport,
		// Logs, events, attach and waits stream; nothing is buffered.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				p.log.Warn("Docker request through the run's socket failed", "run", p.runID, "method", r.Method, "path", r.URL.Path, "error", err)
			}
			dockerError(w, http.StatusBadGateway, "Gitman could not reach the Docker daemon.")
		},
	}
	p.server = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	go func() {
		defer close(p.served)
		if err := p.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.Warn("the run's Docker socket stopped serving", "run", p.runID, "error", err)
		}
	}()
	return p, nil
}

// daemonSocketPaths are the paths that name the daemon's socket on the
// host. /var/run is a link to /run on every current distribution, so a
// mount of either reaches the same socket.
func daemonSocketPaths(hostSocket string) []string {
	socket := path.Clean(hostSocket)
	if socket == "/var/run/docker.sock" || socket == "/run/docker.sock" {
		return []string{"/var/run/docker.sock", "/run/docker.sock"}
	}
	return []string{socket}
}

// Close stops accepting requests and ends those in progress: the run is
// over, so nothing may still be talking to the daemon on its behalf.
func (p *socketProxy) Close() error {
	err := p.server.Close()
	<-p.served
	p.transport.CloseIdleConnections()
	if rmErr := os.Remove(p.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		err = errors.Join(err, rmErr)
	}
	return err
}

func (p *socketProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := apiRoute(r.URL.Path)
	if r.Method == http.MethodPost {
		var rewrite func([]byte) ([]byte, error)
		switch route {
		case "/containers/create":
			rewrite = p.rewriteCreate
		case "/networks/create", "/volumes/create":
			rewrite = p.rewriteLabels
		default:
			if match := containerUpdate.FindStringSubmatch(route); match != nil {
				child, err := p.isChild(r.Context(), match[1])
				if err != nil {
					p.log.Warn("could not check a container before resizing it", "run", p.runID, "container", match[1], "error", err)
					dockerError(w, http.StatusBadGateway, "Gitman could not check the container's owner before updating it.")
					return
				}
				if child {
					rewrite = p.rewriteUpdate
				}
			}
		}
		if rewrite != nil && !p.rewriteBody(w, r, rewrite) {
			return
		}
	}
	p.proxy.ServeHTTP(w, r)
}

// apiRoute is the request path without its version prefix, cleaned the way
// the daemon's router resolves it, so an unusual spelling of a path cannot
// slip past the rewrite while still reaching the same endpoint.
func apiRoute(raw string) string {
	cleaned := path.Clean("/" + raw)
	if prefix := apiVersion.FindString(cleaned); prefix != "" {
		return path.Clean("/" + cleaned[len(prefix):])
	}
	return cleaned
}

// rewriteBody replaces the request's body with rewrite's result. It
// reports false after answering the request itself: a body that cannot be
// read or understood is refused, never forwarded as it was.
func (p *socketProxy) rewriteBody(w http.ResponseWriter, r *http.Request, rewrite func([]byte) ([]byte, error)) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProxiedBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			dockerError(w, http.StatusRequestEntityTooLarge, "Gitman refuses a Docker request body this large.")
			return false
		}
		dockerError(w, http.StatusBadRequest, "Gitman could not read the Docker request.")
		return false
	}
	rewritten, err := rewrite(body)
	if err != nil {
		dockerError(w, http.StatusBadRequest, "Gitman could not apply the run's limits: "+err.Error())
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(rewritten))
	r.ContentLength = int64(len(rewritten))
	r.Header.Set("Content-Length", fmt.Sprint(len(rewritten)))
	r.Header.Del("Transfer-Encoding")
	r.TransferEncoding = nil
	return true
}

// rewriteCreate labels a container as the run's child, lowers its limits
// to the step's, and points a mount of the daemon's socket at the run's.
func (p *socketProxy) rewriteCreate(body []byte) ([]byte, error) {
	spec, err := decodeObject(body, "container specification")
	if err != nil {
		return nil, err
	}
	if err := p.label(spec); err != nil {
		return nil, err
	}
	host, err := objectField(spec, "HostConfig")
	if err != nil {
		return nil, err
	}
	if err := p.clampCreate(host); err != nil {
		return nil, err
	}
	if err := p.redirectSocketMounts(host); err != nil {
		return nil, err
	}
	spec["HostConfig"] = host
	return json.Marshal(spec)
}

// rewriteLabels labels a network or volume the run creates, so it is
// removed with the run's containers. A named volume a container mounts
// without creating it first is not the run's: it outlives the run, as a
// cache does.
func (p *socketProxy) rewriteLabels(body []byte) ([]byte, error) {
	spec, err := decodeObject(body, "specification")
	if err != nil {
		return nil, err
	}
	if err := p.label(spec); err != nil {
		return nil, err
	}
	return json.Marshal(spec)
}

// rewriteUpdate keeps a resize of one of the run's own children within the
// step's limits. Fields an update leaves out stay as they are.
func (p *socketProxy) rewriteUpdate(body []byte) ([]byte, error) {
	update, err := decodeObject(body, "container update")
	if err != nil {
		return nil, err
	}
	memory := int64(p.resources.MemoryMiB) << 20
	if _, ok := update["Memory"]; ok {
		value, err := intValue(update, "Memory")
		if err != nil {
			return nil, err
		}
		if value > 0 && value < memory {
			memory = value
		}
		update["Memory"] = memory
	}
	if _, ok := update["MemorySwap"]; ok {
		// Swap is never added; the cap is the memory limit itself.
		update["MemorySwap"] = memory
	}
	if err := p.clampResources(update, false); err != nil {
		return nil, err
	}
	return json.Marshal(update)
}

// label sets the run's child label and the instance, overwriting whatever
// the request said, and drops a step label a child must never carry.
func (p *socketProxy) label(spec map[string]any) error {
	labels, err := objectField(spec, "Labels")
	if err != nil {
		return err
	}
	delete(labels, runLabel)
	labels[childLabel] = p.runID
	labels[instanceLabel] = p.instance
	spec["Labels"] = labels
	return nil
}

// clampCreate gives a new container the step's limits, or lower ones it
// asked for. Swap is never added: a child, like a step, gets no more than
// its memory limit.
func (p *socketProxy) clampCreate(host map[string]any) error {
	memory := int64(p.resources.MemoryMiB) << 20
	requested, err := intValue(host, "Memory")
	if err != nil {
		return err
	}
	if requested <= 0 || requested > memory {
		requested = memory
	}
	host["Memory"] = requested
	host["MemorySwap"] = requested
	reservation, err := intValue(host, "MemoryReservation")
	if err != nil {
		return err
	}
	if reservation > requested {
		host["MemoryReservation"] = requested
	}
	return p.clampResources(host, true)
}

// clampResources lowers CPU and process limits. When create is true an
// absent limit is set; an update leaves absent fields alone.
func (p *socketProxy) clampResources(host map[string]any, create bool) error {
	cpus := int64(p.resources.CPUs)
	quota, err := intValue(host, "CpuQuota")
	if err != nil {
		return err
	}
	period, err := intValue(host, "CpuPeriod")
	if err != nil {
		return err
	}
	// The daemon refuses NanoCpus together with a quota or period, so a
	// container that asked in those terms is limited in them.
	if quota > 0 || period > 0 {
		if period <= 0 {
			period = 100_000
		}
		if quota <= 0 || quota > cpus*period {
			host["CpuQuota"] = cpus * period
		}
	} else if _, set := host["NanoCpus"]; set || create {
		nano, err := intValue(host, "NanoCpus")
		if err != nil {
			return err
		}
		if nano <= 0 || nano > cpus*1_000_000_000 {
			host["NanoCpus"] = cpus * 1_000_000_000
		}
	}
	if _, set := host["PidsLimit"]; set || create {
		pids, err := intValue(host, "PidsLimit")
		if err != nil {
			return err
		}
		if pids <= 0 || pids > int64(p.resources.PIDs) {
			host["PidsLimit"] = int64(p.resources.PIDs)
		}
	}
	return nil
}

// redirectSocketMounts points a bind of the daemon's socket, in either of
// the forms Docker accepts, at the run's socket instead.
func (p *socketProxy) redirectSocketMounts(host map[string]any) error {
	if raw, ok := host["Binds"]; ok && raw != nil {
		binds, ok := raw.([]any)
		if !ok {
			return errors.New("HostConfig.Binds is not a list")
		}
		for i, entry := range binds {
			bind, ok := entry.(string)
			if !ok {
				return errors.New("HostConfig.Binds holds a value that is not a string")
			}
			source, rest, _ := strings.Cut(bind, ":")
			if p.isDaemonSocket(source) {
				binds[i] = p.path + ":" + rest
			}
		}
	}
	if raw, ok := host["Mounts"]; ok && raw != nil {
		mounts, ok := raw.([]any)
		if !ok {
			return errors.New("HostConfig.Mounts is not a list")
		}
		for _, entry := range mounts {
			mount, ok := entry.(map[string]any)
			if !ok {
				return errors.New("HostConfig.Mounts holds a value that is not an object")
			}
			kind, _ := mount["Type"].(string)
			source, _ := mount["Source"].(string)
			if (kind == "" || kind == "bind") && p.isDaemonSocket(source) {
				mount["Source"] = p.path
			}
		}
	}
	return nil
}

func (p *socketProxy) isDaemonSocket(source string) bool {
	if !filepath.IsAbs(source) {
		return false
	}
	cleaned := path.Clean(source)
	for _, socket := range p.daemonSockets {
		if cleaned == socket {
			return true
		}
	}
	return false
}

// isChild reports whether a container is one of this run's children, by
// asking the daemon for its labels. A container that does not exist is
// not a child; the daemon will say so itself.
func (p *socketProxy) isChild(ctx context.Context, container string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, proxyInspectTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+container+"/json", nil)
	if err != nil {
		return false, err
	}
	res, err := p.transport.RoundTrip(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close() //nolint:errcheck // read-only
	if res.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("inspect returned %s", res.Status)
	}
	var inspected struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxProxiedBody)).Decode(&inspected); err != nil {
		return false, fmt.Errorf("decode container: %w", err)
	}
	return inspected.Config.Labels[childLabel] == p.runID, nil
}

// decodeObject reads one JSON object, keeping numbers exact and every field
// Gitman does not know.
func decodeObject(body []byte, what string) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, fmt.Errorf("the %s is not valid JSON", what)
	}
	if object == nil {
		return nil, fmt.Errorf("the %s is not a JSON object", what)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the %s has trailing data", what)
	}
	return object, nil
}

// objectField returns object[name] as an object, creating it when absent.
func objectField(object map[string]any, name string) (map[string]any, error) {
	raw, ok := object[name]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	field, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not an object", name)
	}
	return field, nil
}

// intValue reads an integer field; absent or null is zero.
func intValue(object map[string]any, name string) (int64, error) {
	raw, ok := object[name]
	if !ok || raw == nil {
		return 0, nil
	}
	switch value := raw.(type) {
	case json.Number:
		n, err := value.Int64()
		if err != nil {
			return 0, fmt.Errorf("%s is not an integer", name)
		}
		return n, nil
	case int64:
		return value, nil
	default:
		return 0, fmt.Errorf("%s is not an integer", name)
	}
}

// dockerError answers in the daemon's own error shape, which the Docker
// client prints as the reason a command failed.
func dockerError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
}
