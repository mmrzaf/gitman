package worker

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/id"
)

// TestProxyWithTheRealDaemon drives the real Docker client through a run's
// socket against the real daemon: the streams a fake cannot reproduce
// (attach with piped input, exec, BuildKit's session) and the labels and
// limits the daemon actually applies. It needs an image already on the
// host, named by GITMAN_TEST_DOCKER_IMAGE, with /bin/sh; it never pulls.
// GITMAN_TEST_DOCKER_NODE_IMAGE, an image with node, adds the check that a
// nested container's own socket mount is the run's. Everything it creates
// carries a fresh run and instance ID and is removed at the end.
// GITMAN_TEST_DOCKER_QUIET_SECONDS adds a nested container attached that
// long without output.
func TestProxyWithTheRealDaemon(t *testing.T) {
	image := os.Getenv("GITMAN_TEST_DOCKER_IMAGE")
	if image == "" {
		t.Skip("GITMAN_TEST_DOCKER_IMAGE is not set")
	}
	upstream, err := daemonSocket()
	if err != nil {
		t.Fatal(err)
	}
	runID, instance := id.New(), id.New()
	resources := config.Resources{MemoryMiB: 256, CPUs: 1, PIDs: 64, WorkspaceGiB: 1, DiskReserveGiB: 1}
	dir := shortTempDir(t)
	proxy, err := newSocketProxy(filepath.Join(dir, "d.sock"), upstream, "/var/run/docker.sock", runID, instance, resources,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	host := &Docker{Binary: "docker", Socket: "/var/run/docker.sock", Instance: instance}
	t.Cleanup(func() {
		_ = proxy.Close()
		if _, err := host.removeRunChildren(context.Background(), runID); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})

	docker := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("docker", args...)
		cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+proxy.path)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	if got := docker("piped through\n", "run", "-i", "--rm", "--pull", "never", "--entrypoint", "/bin/sh", image, "-c", "cat"); got != "piped through" {
		t.Fatalf("docker run -i through the run's socket printed %q", got)
	}

	name := "gitman-proxy-test-" + runID[:8]
	docker("", "run", "-d", "--name", name, "--pull", "never", "--memory", "4g", "--entrypoint", "/bin/sh", image, "-c", "sleep 300")
	if got := docker("", "exec", name, "echo", "exec works"); got != "exec works" {
		t.Fatalf("docker exec printed %q", got)
	}
	limits := docker("", "inspect", "--format",
		`{{index .Config.Labels "gitman.child"}} {{index .Config.Labels "gitman.instance"}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}} {{.HostConfig.NanoCpus}} {{.HostConfig.PidsLimit}}`, name)
	if want := runID + " " + instance + " 268435456 268435456 1000000000 64"; limits != want {
		t.Fatalf("child labels and limits = %q, want %q", limits, want)
	}
	docker("", "update", "--memory", "8g", "--memory-swap", "8g", name)
	if got := docker("", "inspect", "--format", "{{.HostConfig.Memory}}", name); got != "268435456" {
		t.Fatalf("an update raised a child's memory to %s", got)
	}

	network := "gitman-proxy-test-" + runID[:8]
	docker("", "network", "create", network)
	if got := docker("", "network", "inspect", "--format", `{{index .Labels "gitman.child"}}`, network); got != runID {
		t.Fatalf("network label = %q", got)
	}

	buildDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte("FROM "+image+"\nRUN echo built > /built\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tag := "gitman-proxy-test:" + runID[:8]
	docker("", "build", "--pull=false", "-q", "-t", tag, buildDir)
	t.Cleanup(func() { _ = exec.Command("docker", "image", "rm", tag).Run() })

	if node := os.Getenv("GITMAN_TEST_DOCKER_NODE_IMAGE"); node != "" {
		// The nested container asks for the daemon's socket by its host
		// path and creates a container through it; that container must
		// be the run's child too.
		script := `const http=require("http");const r=http.request({socketPath:"/var/run/docker.sock",path:"/containers/create?name=` + name + `-nested",method:"POST",headers:{"Content-Type":"application/json"}},s=>{let b="";s.on("data",d=>b+=d);s.on("end",()=>{console.log(s.statusCode);process.exit(s.statusCode===201?0:1)})});r.end(JSON.stringify({Image:"` + image + `"}))`
		docker("", "run", "--rm", "--pull", "never", "-v", "/var/run/docker.sock:/var/run/docker.sock", node, "node", "-e", script)
		if got := docker("", "inspect", "--format", `{{index .Config.Labels "gitman.child"}} {{.HostConfig.Memory}}`, name+"-nested"); got != runID+" 268435456" {
			t.Fatalf("the nested container's child = %q", got)
		}
	}

	// A named volume the run creates is the run's; an anonymous one goes
	// with its container.
	volume := "gitman-proxy-test-" + runID[:8]
	docker("", "volume", "create", volume)
	if got := docker("", "volume", "inspect", "--format", `{{index .Labels "gitman.child"}}`, volume); got != runID {
		t.Fatalf("volume label = %q", got)
	}
	anonymous := docker("", "run", "-d", "--pull", "never", "-v", "/scratch", "--entrypoint", "/bin/sh", image, "-c", "sleep 300")
	anonymousVolume := docker("", "inspect", "--format", "{{range .Mounts}}{{.Name}}{{end}}", anonymous)

	// Compose talks to the daemon through events, networks, volumes and
	// health waits at once.
	project := t.TempDir()
	composeFile := "services:\n  app:\n    image: " + image + "\n    pull_policy: never\n    entrypoint: [\"/bin/sh\", \"-c\", \"sleep 300\"]\n" +
		"    volumes: [\"data:/data\"]\n    healthcheck:\n      test: [\"CMD\", \"true\"]\n      interval: 1s\n" +
		"volumes:\n  data: {}\n"
	if err := os.WriteFile(filepath.Join(project, "compose.yaml"), []byte(composeFile), 0o644); err != nil {
		t.Fatal(err)
	}
	composeProject := "gitmanproxy" + strings.ToLower(runID[:8])
	docker("", "compose", "--project-directory", project, "-p", composeProject, "up", "-d", "--wait")
	if got := docker("", "inspect", "--format", `{{index .Config.Labels "gitman.child"}} {{.HostConfig.Memory}}`, composeProject+"-app-1"); got != runID+" 268435456" {
		t.Fatalf("compose service = %q", got)
	}

	// A step that waits silently on a nested container for longer than
	// any ordinary timeout keeps its stream: the run that brought this
	// socket about was a child attached for hours.
	if quiet := os.Getenv("GITMAN_TEST_DOCKER_QUIET_SECONDS"); quiet != "" {
		start := time.Now()
		if got := docker("", "run", "--rm", "--pull", "never", "--entrypoint", "/bin/sh", image, "-c", "sleep "+quiet+"; echo awake"); got != "awake" {
			t.Fatalf("a quiet attached container printed %q", got)
		}
		t.Logf("a silent attached container ran %s through the run's socket", time.Since(start).Round(time.Second))
	}

	if err := proxy.Close(); err != nil {
		t.Fatal(err)
	}
	removed, err := host.removeRunChildren(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if removed == 0 {
		t.Fatal("no child container was removed")
	}
	for _, kind := range []string{"container", "network", "volume"} {
		out, err := exec.Command("docker", kind, "ls", "-q", "--filter", "label=gitman.child="+runID).Output()
		if kind == "container" {
			out, err = exec.Command("docker", "ps", "-aq", "--filter", "label=gitman.child="+runID).Output()
		}
		if err != nil || strings.TrimSpace(string(out)) != "" {
			t.Fatalf("child %ss left after removal: %q %v", kind, out, err)
		}
	}
	if err := exec.Command("docker", "volume", "inspect", anonymousVolume).Run(); err == nil {
		t.Fatalf("the anonymous volume %s outlived its container", anonymousVolume)
	}
}
