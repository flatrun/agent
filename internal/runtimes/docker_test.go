package runtimes

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
)

const testImage = "busybox:latest"

type cancelCreateTransport struct {
	http.RoundTripper
	cancel context.CancelFunc
	called bool
}

func (c *cancelCreateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := c.RoundTripper.RoundTrip(req)
	if err != nil || req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/containers/create") || response.StatusCode != http.StatusCreated {
		return response, err
	}
	c.called = true
	c.cancel()
	if err := req.Context().Err(); err != nil {
		response.Body.Close()
		return nil, err
	}
	return response, nil
}

func cancelDuringDockerCreate(t *testing.T, d *Docker, cancel context.CancelFunc) *cancelCreateTransport {
	t.Helper()
	original := d.cli
	httpClient := original.HTTPClient()
	transport := &cancelCreateTransport{RoundTripper: httpClient.Transport, cancel: cancel}
	httpClient.Transport = transport
	cli, err := client.NewClientWithOpts(client.WithHost(original.DaemonHost()), client.WithVersion(original.ClientVersion()), client.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	d.cli = cli
	t.Cleanup(func() {
		d.cli = original
		left, err := d.Leftovers(context.Background())
		if err != nil {
			t.Error(err)
		}
		for _, id := range left {
			if err := d.DestroyByID(context.Background(), id); err != nil {
				t.Error(err)
			}
		}
	})
	return transport
}

func TestDockerCreateCancellationLeavesNoContainer(t *testing.T) {
	d := dockerRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook := cancelDuringDockerCreate(t, d, cancel)
	instance, err := d.Create(ctx, Spec{Image: testImage, Command: []string{"true"}})
	if !hook.called {
		t.Fatalf("create never reached cancellation hook: %v", err)
	}
	if instance != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("create = %v, %v; want nil, canceled", instance, err)
	}
	left, err := d.Leftovers(context.Background())
	if err != nil || len(left) != 0 {
		t.Fatalf("containers remain after canceled create: %v (err %v)", left, err)
	}
}

func dockerRuntime(t *testing.T) *Docker {
	t.Helper()
	if testing.Short() {
		t.Skip("needs a Docker daemon")
	}
	d, err := NewDocker()
	if err != nil {
		t.Skipf("docker client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Available(ctx); err != nil {
		t.Skip(err)
	}
	d.Scope = uuid.NewString()
	d.EgressSubnet = os.Getenv("FLATRUN_TEST_EGRESS_SUBNET")
	return d
}

func create(t *testing.T, d *Docker, spec Spec) Instance {
	t.Helper()
	inst, err := d.Create(context.Background(), spec)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = inst.Destroy(context.Background()) })
	return inst
}

func assertGone(t *testing.T, d *Docker, id string) {
	t.Helper()
	left, err := d.Leftovers(context.Background())
	if err != nil {
		t.Fatalf("leftovers: %v", err)
	}
	if slices.Contains(left, id) {
		t.Fatalf("instance %s left a container behind", id)
	}
}

func TestDockerRunToCompletion(t *testing.T) {
	d := dockerRuntime(t)
	ctx := context.Background()

	inst := create(t, d, Spec{
		Image:   testImage,
		Command: []string{"sh", "-c", `mkdir -p /out && echo "$GREETING" > /out/report.txt && echo started && echo oops >&2`},
		Env:     map[string]string{"GREETING": "hello from the run"},
	})
	if err := inst.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	exit, err := inst.Wait(ctx)
	if err != nil || exit.Code != 0 {
		t.Fatalf("wait: exit %d, err %v", exit.Code, err)
	}

	logs, err := inst.Logs(ctx, false)
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	out, _ := io.ReadAll(logs)
	logs.Close()
	if !strings.Contains(string(out), "started") || !strings.Contains(string(out), "oops") {
		t.Fatalf("logs missing stdout or stderr: %q", out)
	}

	stream, err := inst.CopyOut(ctx, "/out/report.txt")
	if err != nil {
		t.Fatalf("copy out: %v", err)
	}
	defer stream.Close()
	tr := tar.NewReader(stream)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("read tar: %v", err)
	}
	body, _ := io.ReadAll(tr)
	if hdr.Name != "report.txt" || strings.TrimSpace(string(body)) != "hello from the run" {
		t.Fatalf("artifact %q = %q", hdr.Name, body)
	}

	if err := inst.Destroy(ctx); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	if err := inst.Destroy(ctx); err != nil {
		t.Fatalf("second destroy: %v", err)
	}
	assertGone(t, d, inst.ID())
}

func TestDockerNonZeroExit(t *testing.T) {
	d := dockerRuntime(t)
	ctx := context.Background()

	inst := create(t, d, Spec{Image: testImage, Command: []string{"sh", "-c", "exit 3"}})
	if err := inst.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	exit, err := inst.Wait(ctx)
	if err != nil || exit.Code != 3 {
		t.Fatalf("wait: exit %d, err %v", exit.Code, err)
	}
}

func TestDockerStopEndsLongRunningInstance(t *testing.T) {
	d := dockerRuntime(t)
	ctx := context.Background()

	inst := create(t, d, Spec{Image: testImage, Command: []string{"sleep", "300"}})
	if err := inst.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := make(chan Exit, 1)
	go func() {
		exit, _ := inst.Wait(ctx)
		done <- exit
	}()

	if err := inst.Stop(ctx, time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case exit := <-done:
		if exit.Code == 0 {
			t.Fatalf("stopped instance reported success")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("instance still running after stop")
	}
}

func TestDockerNetworkDeniedByDefault(t *testing.T) {
	d := dockerRuntime(t)
	ctx := context.Background()

	inst := create(t, d, Spec{Image: testImage, Command: []string{"sh", "-c", "ls /sys/class/net"}})
	if err := inst.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := inst.Wait(ctx); err != nil {
		t.Fatalf("wait: %v", err)
	}
	logs, err := inst.Logs(ctx, false)
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	out, _ := io.ReadAll(logs)
	logs.Close()
	if ifaces := strings.Fields(string(out)); !slices.Equal(ifaces, []string{"lo"}) {
		t.Fatalf("interfaces = %v, want only lo", ifaces)
	}
}

// egress creates an instance on the shared egress network. A daemon whose
// address pools are all taken cannot create that network unless
// FLATRUN_TEST_EGRESS_SUBNET names a free CIDR, so the test is skipped.
func egress(t *testing.T, d *Docker, command ...string) Instance {
	t.Helper()
	inst, err := d.Create(context.Background(), Spec{Image: testImage, Command: command, Network: Network{Egress: true}})
	if err != nil && strings.Contains(err.Error(), "fully subnetted") {
		t.Skipf("no free address pool on this daemon: %v", err)
	}
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = inst.Destroy(context.Background()) })
	return inst
}

func TestDockerEgressInstancesCannotReachEachOther(t *testing.T) {
	d := dockerRuntime(t)
	ctx := context.Background()

	target := egress(t, d, "sleep", "300")
	if err := target.Start(ctx); err != nil {
		t.Fatalf("start target: %v", err)
	}
	info, err := d.cli.ContainerInspect(ctx, target.(*dockerInstance).container)
	if err != nil {
		t.Fatalf("inspect target: %v", err)
	}
	addr := info.NetworkSettings.Networks[EgressNetwork].IPAddress
	if addr == "" {
		t.Fatal("target has no address on the egress network")
	}

	probe := egress(t, d, "ping", "-c", "1", "-W", "2", addr)
	if err := probe.Start(ctx); err != nil {
		t.Fatalf("start probe: %v", err)
	}
	exit, err := probe.Wait(ctx)
	if err != nil {
		t.Fatalf("wait probe: %v", err)
	}
	if exit.Code == 0 {
		t.Fatalf("probe reached %s on the shared egress network", addr)
	}
}

func TestDockerDestroyByIDRemovesOrphans(t *testing.T) {
	d := dockerRuntime(t)
	ctx := context.Background()

	inst := create(t, d, Spec{Image: testImage, Command: []string{"sleep", "300"}})
	if err := inst.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	left, err := d.Leftovers(ctx)
	if err != nil || !slices.Contains(left, inst.ID()) {
		t.Fatalf("leftovers %v (err %v) missing live instance", left, err)
	}
	if err := d.DestroyByID(ctx, inst.ID()); err != nil {
		t.Fatalf("destroy by id: %v", err)
	}
	assertGone(t, d, inst.ID())
}

func TestDockerCreateRejectsMissingImage(t *testing.T) {
	d := dockerRuntime(t)
	if _, err := d.Create(context.Background(), Spec{}); err == nil {
		t.Fatal("create without image succeeded")
	} else if errors.Is(err, ErrUnavailable) {
		t.Fatalf("unexpected unavailable error: %v", err)
	}
}

func TestDockerCleanupIsScoped(t *testing.T) {
	first := dockerRuntime(t)
	second := dockerRuntime(t)
	ctx := context.Background()
	firstInstance := create(t, first, Spec{Image: testImage, Command: []string{"sleep", "30"}})
	secondInstance := create(t, second, Spec{
		Image:   testImage,
		Command: []string{"sleep", "30"},
		Labels:  map[string]string{ScopeLabel: first.Scope},
	})
	for _, instance := range []Instance{firstInstance, secondInstance} {
		if err := instance.Start(ctx); err != nil {
			t.Fatal(err)
		}
	}
	leftovers, err := first.Leftovers(ctx)
	if err != nil || !slices.Equal(leftovers, []string{firstInstance.ID()}) {
		t.Fatalf("first scope leftovers: %v %v", leftovers, err)
	}
	if err := first.DestroyByID(ctx, secondInstance.ID()); err != nil {
		t.Fatal(err)
	}
	for _, id := range leftovers {
		if err := first.DestroyByID(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	assertGone(t, first, firstInstance.ID())
	info, err := second.cli.ContainerInspect(ctx, secondInstance.(*dockerInstance).container)
	if err != nil || !info.State.Running {
		t.Fatalf("cleanup stopped the other scope's instance: %v %v", info.State, err)
	}
	leftovers, err = second.Leftovers(ctx)
	if err != nil || !slices.Equal(leftovers, []string{secondInstance.ID()}) {
		t.Fatalf("second scope leftovers: %v %v", leftovers, err)
	}
}

func TestDecodeImagePullError(t *testing.T) {
	stream := strings.NewReader("{\"status\":\"Pulling from library/busybox\"}\n{\"errorDetail\":{\"message\":\"manifest unknown\"},\"error\":\"manifest unknown\"}\n")
	if err := decodeImagePull(stream); err == nil || err.Error() != "manifest unknown" {
		t.Fatalf("pull error = %v", err)
	}
}

func TestDockerRunnerCacheAndPrivilegePolicy(t *testing.T) {
	image := os.Getenv("FLATRUN_RUNNER_TEST_IMAGE")
	if image == "" {
		t.Skip("set FLATRUN_RUNNER_TEST_IMAGE to the built runner image")
	}
	d := dockerRuntime(t)
	t.Cleanup(func() {
		volumes, err := d.cli.VolumeList(context.Background(), volume.ListOptions{Filters: filters.NewArgs(filters.Arg("label", ScopeLabel+"="+d.Scope), filters.Arg("label", CacheLabel+"=true"))})
		if err != nil {
			t.Error(err)
			return
		}
		for _, v := range volumes.Volumes {
			if err := d.cli.VolumeRemove(context.Background(), v.Name, false); err != nil {
				t.Error(err)
			}
		}
	})
	for pass := 0; pass < 2; pass++ {
		command := `if sudo -n true; then echo unexpected-sudo >&2; exit 1; fi; printf saved > "$GOCACHE-probe"`
		if pass == 1 {
			command = `test "$(cat "$GOCACHE-probe")" = saved; test -s /flatrun-cache/.flatrun-last-used; sudo -n true`
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		instance, err := d.Create(ctx, Spec{Image: image, Command: []string{"bash", "-euc", command}, CacheKey: "repository-main", AllowPrivilegeEscalation: pass == 1, Resources: Resources{CPUs: 2, Memory: 4 << 30}})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if err = instance.Start(ctx); err != nil {
			_ = instance.Destroy(context.Background())
			cancel()
			t.Fatal(err)
		}
		exit, err := instance.Wait(ctx)
		logs, logErr := instance.Logs(ctx, false)
		var output []byte
		if logErr == nil {
			output, _ = io.ReadAll(logs)
			logs.Close()
		}
		cleanupErr := instance.Destroy(context.Background())
		cancel()
		if err != nil || exit.Code != 0 || cleanupErr != nil || logErr != nil {
			t.Fatalf("pass %d: exit=%d wait=%v cleanup=%v logs=%v: %s", pass, exit.Code, err, cleanupErr, logErr, output)
		}
	}
}

func TestDockerRunnerConcurrentCacheSharing(t *testing.T) {
	image := os.Getenv("FLATRUN_RUNNER_TEST_IMAGE")
	if image == "" {
		t.Skip("set FLATRUN_RUNNER_TEST_IMAGE to the built runner image")
	}
	d := dockerRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var instances []Instance
	t.Cleanup(func() {
		for _, instance := range instances {
			if err := instance.Destroy(context.Background()); err != nil {
				t.Error(err)
			}
		}
		volumes, err := d.cli.VolumeList(context.Background(), volume.ListOptions{Filters: filters.NewArgs(filters.Arg("label", ScopeLabel+"="+d.Scope), filters.Arg("label", CacheLabel+"=true"))})
		if err != nil {
			t.Error(err)
			return
		}
		for _, v := range volumes.Volumes {
			if err := d.cli.VolumeRemove(context.Background(), v.Name, false); err != nil {
				t.Error(err)
			}
		}
	})
	commands := []string{
		`printf shared > "$GOCACHE-probe"; printf private > "$RUNNER_TOOL_CACHE/private-probe"`,
		`test "$(cat "$GOCACHE-probe")" = shared; test ! -e "$RUNNER_TOOL_CACHE/private-probe"; test -s /flatrun-cache/shared/.flatrun-last-used`,
	}
	for _, command := range commands {
		instance, err := d.Create(ctx, Spec{Image: image, Command: []string{"bash", "-euc", command}, CacheKey: "repository-main", Resources: Resources{CPUs: 2, Memory: 4 << 30}})
		if err != nil {
			t.Fatal(err)
		}
		instances = append(instances, instance)
	}
	for index, instance := range instances {
		if err := instance.Start(ctx); err != nil {
			t.Fatal(err)
		}
		exit, err := instance.Wait(ctx)
		logs, logErr := instance.Logs(ctx, false)
		var output []byte
		if logErr == nil {
			output, _ = io.ReadAll(logs)
			logs.Close()
		}
		if err != nil || exit.Code != 0 || logErr != nil {
			t.Fatalf("worker %d: exit=%d wait=%v logs=%v: %s", index, exit.Code, err, logErr, output)
		}
	}
}

func TestEgressNetworkRequiresExplicitIsolation(t *testing.T) {
	for _, tc := range []struct {
		driver, icc string
		valid       bool
	}{
		{"bridge", "false", true}, {"bridge", "true", false}, {"bridge", "", false}, {"overlay", "false", false},
	} {
		n := network.Inspect{Driver: tc.driver}
		if tc.icc != "" {
			n.Options = map[string]string{"com.docker.network.bridge.enable_icc": tc.icc}
		}
		if (validateEgressNetwork(n) == nil) != tc.valid {
			t.Errorf("unexpected result for driver %q and ICC %q", tc.driver, tc.icc)
		}
	}
}
