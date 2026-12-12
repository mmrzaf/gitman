package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/config"
)

// shortTempDir is a temporary directory short enough to hold a socket:
// t.TempDir carries the test's name and can pass the 107-byte limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// fakeDaemon stands in for the Docker daemon behind a run's socket. It
// records each request and answers container inspects from labels.
type fakeDaemon struct {
	mu       sync.Mutex
	requests []recordedRequest
	labels   map[string]map[string]string
}

type recordedRequest struct {
	Method, Path string
	Body         []byte
}

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{Method: r.Method, Path: r.URL.Path, Body: body})
	labels := f.labels
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/containers/"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/json")
		if l, ok := labels[id]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"Config": map[string]any{"Labels": l}})
			return
		}
		http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
	case strings.HasSuffix(r.URL.Path, "/attach"):
		// An upgraded stream that echoes what it reads until the client
		// half-closes, then ends: how docker run -i behaves.
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "tcp")
		w.WriteHeader(http.StatusSwitchingProtocols)
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = brw.Flush()
		data, _ := io.ReadAll(brw)
		_, _ = conn.Write(bytes.ToUpper(data))
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"created"}`))
	}
}

func (f *fakeDaemon) last(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("the daemon received no request")
	}
	return f.requests[len(f.requests)-1]
}

func (f *fakeDaemon) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// startProxy starts a fake daemon and a run's socket in front of it.
func startProxy(t *testing.T, labels map[string]map[string]string) (*socketProxy, *fakeDaemon, *http.Client) {
	t.Helper()
	dir := shortTempDir(t)
	daemon := &fakeDaemon{labels: labels}
	upstream := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", upstream)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: daemon, ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	resources := config.Resources{MemoryMiB: 512, CPUs: 2, PIDs: 64, WorkspaceGiB: 1, DiskReserveGiB: 1}
	proxy, err := newSocketProxy(filepath.Join(dir, "run.sock"), upstream, "/var/run/docker.sock", "run-1", "instance-1", resources,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", proxy.path)
	}}}
	return proxy, daemon, client
}

func post(t *testing.T, client *http.Client, path, body string) *http.Response {
	t.Helper()
	res, err := client.Post("http://docker"+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func decoded(t *testing.T, body []byte) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		t.Fatalf("forwarded body is not JSON: %v: %s", err, body)
	}
	return object
}

func TestProxyLabelsAndCapsAContainer(t *testing.T) {
	_, daemon, client := startProxy(t, nil)
	res := post(t, client, "/v1.47/containers/create?name=child", `{"Image":"alpine","Env":["A=1"],"Labels":{"keep":"me"},"HostConfig":{"Privileged":false}}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", res.StatusCode)
	}
	got := decoded(t, daemon.last(t).Body)
	labels := got["Labels"].(map[string]any)
	if labels[childLabel] != "run-1" || labels[instanceLabel] != "instance-1" || labels["keep"] != "me" {
		t.Fatalf("labels = %v", labels)
	}
	host := got["HostConfig"].(map[string]any)
	want := map[string]string{"Memory": "536870912", "MemorySwap": "536870912", "NanoCpus": "2000000000", "PidsLimit": "64"}
	for field, value := range want {
		if host[field].(json.Number).String() != value {
			t.Errorf("HostConfig.%s = %v, want %s", field, host[field], value)
		}
	}
	if got["Image"] != "alpine" || host["Privileged"] != false {
		t.Fatalf("fields the proxy does not own were changed: %v", got)
	}
}

// A step must not be able to pass a container off as another run's, as a
// step container, or as no run's at all by naming the labels itself.
func TestProxyOverwritesSpoofedLabels(t *testing.T) {
	_, daemon, client := startProxy(t, nil)
	post(t, client, "/containers/create", `{"Labels":{"gitman.child":"other-run","gitman.run":"other-run","gitman.instance":"other"}}`)
	labels := decoded(t, daemon.last(t).Body)["Labels"].(map[string]any)
	if labels[childLabel] != "run-1" || labels[instanceLabel] != "instance-1" {
		t.Fatalf("labels = %v", labels)
	}
	if _, ok := labels[runLabel]; ok {
		t.Fatalf("a child kept the step label: %v", labels)
	}
}

func TestProxyKeepsLowerLimitsAndLowersHigherOnes(t *testing.T) {
	_, daemon, client := startProxy(t, nil)
	post(t, client, "/containers/create", `{"HostConfig":{"Memory":104857600,"MemorySwap":-1,"MemoryReservation":209715200,"NanoCpus":500000000,"PidsLimit":-1}}`)
	host := decoded(t, daemon.last(t).Body)["HostConfig"].(map[string]any)
	for field, value := range map[string]string{"Memory": "104857600", "MemorySwap": "104857600", "MemoryReservation": "104857600", "NanoCpus": "500000000", "PidsLimit": "64"} {
		if host[field].(json.Number).String() != value {
			t.Errorf("HostConfig.%s = %v, want %s", field, host[field], value)
		}
	}

	post(t, client, "/containers/create", `{"HostConfig":{"Memory":99999999999,"NanoCpus":64000000000,"PidsLimit":100000}}`)
	host = decoded(t, daemon.last(t).Body)["HostConfig"].(map[string]any)
	for field, value := range map[string]string{"Memory": "536870912", "NanoCpus": "2000000000", "PidsLimit": "64"} {
		if host[field].(json.Number).String() != value {
			t.Errorf("HostConfig.%s = %v, want %s", field, host[field], value)
		}
	}
}

// The daemon refuses NanoCpus beside a quota or period, so a container that
// asks in those terms is limited in them.
func TestProxyLimitsCPUInTheTermsTheContainerUsed(t *testing.T) {
	_, daemon, client := startProxy(t, nil)
	post(t, client, "/containers/create", `{"HostConfig":{"CpuPeriod":50000,"CpuQuota":400000}}`)
	host := decoded(t, daemon.last(t).Body)["HostConfig"].(map[string]any)
	if _, ok := host["NanoCpus"]; ok {
		t.Fatalf("NanoCpus was added beside a quota: %v", host)
	}
	if host["CpuQuota"].(json.Number).String() != "100000" {
		t.Fatalf("CpuQuota = %v, want two CPUs of a 50ms period", host["CpuQuota"])
	}
}

func TestProxyPointsNestedSocketMountsAtTheRun(t *testing.T) {
	proxy, daemon, client := startProxy(t, nil)
	post(t, client, "/containers/create", `{"HostConfig":{
		"Binds":["/var/run/docker.sock:/var/run/docker.sock","/run/docker.sock:/sock:ro","/srv/data:/data"],
		"Mounts":[{"Type":"bind","Source":"/var/run/../run/docker.sock","Target":"/var/run/docker.sock"},{"Type":"volume","Source":"/var/run/docker.sock","Target":"/v"}]}}`)
	host := decoded(t, daemon.last(t).Body)["HostConfig"].(map[string]any)
	binds := host["Binds"].([]any)
	if binds[0] != proxy.path+":/var/run/docker.sock" || binds[1] != proxy.path+":/sock:ro" || binds[2] != "/srv/data:/data" {
		t.Fatalf("Binds = %v", binds)
	}
	mounts := host["Mounts"].([]any)
	if mounts[0].(map[string]any)["Source"] != proxy.path {
		t.Fatalf("bind mount of the daemon's socket was not redirected: %v", mounts[0])
	}
	if mounts[1].(map[string]any)["Source"] != "/var/run/docker.sock" {
		t.Fatalf("a volume named like the socket was changed: %v", mounts[1])
	}
}

// An unusual spelling of the create path still reaches the daemon's create
// endpoint, so it must still be rewritten.
func TestProxyRewritesEveryPathSpellingOfCreate(t *testing.T) {
	for _, path := range []string{"/containers/create", "/v1.24/containers/create", "//v1.47//containers/create", "/v1.47/images/../containers/create", "/v1.47/containers%2Fcreate"} {
		_, daemon, client := startProxy(t, nil)
		post(t, client, path, `{}`)
		labels, _ := decoded(t, daemon.last(t).Body)["Labels"].(map[string]any)
		if labels[childLabel] != "run-1" {
			t.Errorf("%s was forwarded without the run's label: %s", path, daemon.last(t).Body)
		}
	}
}

func TestProxyRefusesWhatItCannotRewrite(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":       `{"Image":`,
		"not an object":  `["alpine"]`,
		"trailing data":  `{} {}`,
		"labels list":    `{"Labels":["a"]}`,
		"memory string":  `{"HostConfig":{"Memory":"1g"}}`,
		"binds object":   `{"HostConfig":{"Binds":{"a":"b"}}}`,
		"host config 42": `{"HostConfig":42}`,
	} {
		_, daemon, client := startProxy(t, nil)
		res := post(t, client, "/containers/create", body)
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, res.StatusCode)
		}
		if daemon.count() != 0 {
			t.Errorf("%s: the request reached the daemon", name)
		}
	}
	_, daemon, client := startProxy(t, nil)
	res := post(t, client, "/containers/create", `{"Image":"`+strings.Repeat("a", maxProxiedBody)+`"}`)
	if res.StatusCode != http.StatusRequestEntityTooLarge || daemon.count() != 0 {
		t.Fatalf("an oversized body: status %d, forwarded %d", res.StatusCode, daemon.count())
	}
}

func TestProxyLabelsNetworksAndVolumes(t *testing.T) {
	for _, path := range []string{"/v1.47/networks/create", "/v1.47/volumes/create"} {
		_, daemon, client := startProxy(t, nil)
		post(t, client, path, `{"Name":"test","Labels":{"com.docker.compose.project":"shop","gitman.child":"other-run"}}`)
		labels := decoded(t, daemon.last(t).Body)["Labels"].(map[string]any)
		if labels[childLabel] != "run-1" || labels[instanceLabel] != "instance-1" || labels["com.docker.compose.project"] != "shop" {
			t.Fatalf("%s labels = %v", path, labels)
		}
	}
}

func TestProxyCapsUpdatesOfItsOwnChildrenOnly(t *testing.T) {
	_, daemon, client := startProxy(t, map[string]map[string]string{
		"mine":   {childLabel: "run-1"},
		"theirs": {"com.docker.compose.project": "shop"},
	})
	post(t, client, "/v1.47/containers/mine/update", `{"Memory":0,"MemorySwap":-1,"PidsLimit":0}`)
	update := decoded(t, daemon.last(t).Body)
	for field, value := range map[string]string{"Memory": "536870912", "MemorySwap": "536870912", "PidsLimit": "64"} {
		if update[field].(json.Number).String() != value {
			t.Errorf("update %s = %v, want %s", field, update[field], value)
		}
	}
	original := `{"Memory":99999999999}`
	post(t, client, "/v1.47/containers/theirs/update", original)
	if got := string(daemon.last(t).Body); got != original {
		t.Fatalf("an update of a container that is not the run's was changed: %s", got)
	}
}

func TestProxyPassesOtherRequestsThrough(t *testing.T) {
	_, daemon, client := startProxy(t, nil)
	body := `{"AttachStdout":true,"Cmd":["sh"]}`
	post(t, client, "/v1.47/containers/abc/exec", body)
	if got := daemon.last(t); got.Path != "/v1.47/containers/abc/exec" || string(got.Body) != body {
		t.Fatalf("forwarded %s %s", got.Path, got.Body)
	}
}

// docker run -i closes its side of the stream when stdin ends and then
// reads the container's output; the proxy must pass the half-close on and
// keep the other direction open.
func TestProxyCarriesHalfClosedUpgradedStreams(t *testing.T) {
	proxy, _, _ := startProxy(t, nil)
	conn, err := net.Dial("unix", proxy.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = io.WriteString(conn, "POST /v1.47/containers/abc/attach?stream=1&stdin=1 HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Length: 0\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if _, err := io.WriteString(conn, "piped input"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading the container's output: %v", err)
	}
	if string(out) != "PIPED INPUT" {
		t.Fatalf("output = %q", out)
	}
}

func TestProxyRefusesASocketPathTooLongToBind(t *testing.T) {
	long := "/" + strings.Repeat("d", maxUnixSocketPath)
	_, err := newSocketProxy(long, "/var/run/docker.sock", "/var/run/docker.sock", "run", "instance", config.Resources{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "shorter data directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestProxyCloseRemovesTheSocket(t *testing.T) {
	proxy, _, _ := startProxy(t, nil)
	if err := proxy.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(proxy.path); !os.IsNotExist(err) {
		t.Fatalf("socket still present: %v", err)
	}
}

func TestAPIRoute(t *testing.T) {
	for raw, want := range map[string]string{
		"/containers/create":          "/containers/create",
		"/v1.47/containers/create":    "/containers/create",
		"/v1/containers/create":       "/containers/create",
		"//v1.47//containers/create/": "/containers/create",
		"/v1.47":                      "/v1.47",
		"/version":                    "/version",
	} {
		if got := apiRoute(raw); got != want {
			t.Errorf("apiRoute(%q) = %q, want %q", raw, got, want)
		}
	}
}
