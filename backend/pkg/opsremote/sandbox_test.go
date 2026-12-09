package opsremote

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSandboxCommand_TakesAShapeAndKeepsTheHostReadOnlyInBoth(t *testing.T) {
	t.Parallel()

	probe, err := SandboxCommand(SandboxImageDefault, SandboxModeProbe)
	if err != nil {
		t.Fatalf("probe shape: %v", err)
	}

	workshop, err := SandboxCommand(SandboxImageDefault, SandboxModeWorkshop)
	if err != nil {
		t.Fatalf("workshop shape: %v", err)
	}

	shared := []string{
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=256",
		"-v /proc:/host/proc:ro",
		"-v /sys:/host/sys:ro",
	}
	neverAllowed := []string{"--privileged", "--pid=host", "docker.sock", "-v /proc:/host/proc "}
	hostWritable := []string{"-v /proc:/host/proc:rw", "-v /sys:/host/sys:rw", "/:/host"}

	for _, command := range []string{probe, workshop} {
		for _, flag := range shared {
			if !strings.Contains(command, flag) {
				t.Errorf("shape is missing %q, so the host is not read-only: %s", flag, command)
			}
		}
		for _, flag := range append(neverAllowed, hostWritable...) {
			if strings.Contains(command, flag) {
				t.Errorf("shape carries %q, which hands the host to the script: %s", flag, command)
			}
		}
		if !strings.HasSuffix(command, " "+SandboxImageDefault+" sh -s") {
			t.Errorf("the script must arrive on stdin, command ends with %q", command)
		}
	}

	for _, flag := range []string{"--network=none", "--read-only"} {
		if !strings.Contains(probe, flag) {
			t.Errorf("the probe shape must carry %q: %s", flag, probe)
		}
		if strings.Contains(workshop, flag) {
			t.Errorf("the workshop shape must not carry %q, or nothing can be installed: %s", flag, workshop)
		}
	}
}

func TestSandboxCommand_RefusesAShapeItDoesNotKnow(t *testing.T) {
	t.Parallel()

	command, err := SandboxCommand(SandboxImageDefault, SandboxMode("root"))
	if err == nil {
		t.Fatalf("got command %q and no error, want a refusal", command)
	}
	if !strings.Contains(err.Error(), "未知的采集容器形状") {
		t.Errorf("got error %q, want it to name the unknown shape", err)
	}
}

func TestValidateSandboxImage_RefusesWhatIsNotAnImageName(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		image string
		ok    bool
	}{
		{name: "default", image: "", ok: true},
		{name: "debian", image: "debian:latest", ok: true},
		{name: "registry with port", image: "registry.local:5000/tools/probe:1", ok: true},
		{name: "flag injection", image: "debian --privileged", ok: false},
		{name: "command substitution", image: "debian:$(id)", ok: false},
		{name: "newline", image: "debian:latest\nsh -c", ok: false},
		{name: "leading dash", image: "-v/:/host", ok: false},
		{name: "semicolon", image: "debian;reboot", ok: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ValidateSandboxImage(tc.image)
			if tc.ok {
				if err != nil {
					t.Fatalf("image %q refused: %v", tc.image, err)
				}
				if got == "" {
					t.Fatalf("image %q accepted but came back empty", tc.image)
				}
				return
			}

			if err == nil {
				t.Fatalf("image %q accepted as %q, want a refusal", tc.image, got)
			}
		})
	}
}

func TestImageRefusal_LetsTheAgentSeeWhatTheHostAlreadyHas(t *testing.T) {
	t.Parallel()

	if err := imageRefusal("debian:latest", true, false, nil); err != nil {
		t.Fatalf("an image that is present was refused: %v", err)
	}
	if err := imageRefusal("debian:latest", false, true, nil); err != nil {
		t.Fatalf("pulling is allowed but the image was refused: %v", err)
	}

	err := imageRefusal("alpine:latest", false, false, []string{"debian:latest", "postgres:16"})
	if err == nil {
		t.Fatal("an image that is absent without pull rights was accepted")
	}
	for _, want := range []string{"alpine:latest", "OPSAGI_SANDBOX_PULL", "debian:latest", "postgres:16"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err.Error(), want)
		}
	}

	empty := imageRefusal("alpine:latest", false, false, nil)
	if empty == nil || !strings.Contains(empty.Error(), "没有可用的镜像") {
		t.Errorf("refusal %v does not say the host has nothing to offer", empty)
	}
}

// A host whose images the account may not list is not a host without images.
// Reading the denial as an empty list sent the agent to look for a pull switch
// on a machine that had twenty-six images.
func TestDockerDenied_ReadsTheDaemonsRefusalAsAPermissionProblem(t *testing.T) {
	t.Parallel()

	denied := []string{
		"permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock",
		"Got permission denied while trying to connect to the Docker daemon socket",
	}
	for _, stderr := range denied {
		if !dockerDenied(stderr) {
			t.Errorf("stderr %q was not read as a denial, so the agent is told the host has no images", stderr)
		}
	}

	ordinary := []string{
		"",
		"Error: No such image: debian:latest",
		"REPOSITORY TAG IMAGE ID",
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
	}
	for _, stderr := range ordinary {
		if dockerDenied(stderr) {
			t.Errorf("stderr %q was read as a denial, so an absent image is reported as a permission problem", stderr)
		}
	}
}

func TestDockerFailure_DistinguishesPermissionFromAnUnreachableDaemon(t *testing.T) {
	t.Parallel()

	permission := "permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock"
	if !errors.Is(dockerFailure(permission), ErrDockerPermission) {
		t.Errorf("permission stderr was not classified as ErrDockerPermission: %v", dockerFailure(permission))
	}

	unreachable := "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"
	if !errors.Is(dockerFailure(unreachable), ErrDockerUnreachable) {
		t.Errorf("unreachable stderr was not classified as ErrDockerUnreachable: %v", dockerFailure(unreachable))
	}
	if dockerDenied(unreachable) {
		t.Error("an unreachable daemon was reported as a permission problem")
	}
	if dockerFailure("Error: No such image: debian:latest") != nil {
		t.Error("an absent image was classified as an access failure")
	}
}

func TestPermissionRefusal_NamesTheAccountRatherThanThePullSwitch(t *testing.T) {
	t.Parallel()

	err := permissionRefusal("alpine:latest")
	for _, want := range []string{"docker", "权限", "alpine:latest"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "没有可用的镜像") {
		t.Errorf("refusal %q claims the host has no images, which is the misreading this replaces", err.Error())
	}
}

func TestSandboxCommand_ForbidsImplicitPulls(t *testing.T) {
	t.Parallel()

	for _, mode := range []SandboxMode{SandboxModeProbe, SandboxModeWorkshop} {
		command, err := SandboxCommand(SandboxImageDefault, mode)
		if err != nil {
			t.Fatalf("%s shape: %v", mode, err)
		}
		if !strings.Contains(command, "--pull=never") {
			t.Errorf("%s shape can pull an image implicitly: %s", mode, command)
		}
	}
}

func TestPreflightSandbox_RefusesWorkshopBeforeAnyRun(t *testing.T) {
	t.Parallel()

	_, err := PreflightSandbox("debian:latest", SandboxModeWorkshop, SandboxCapabilities{Network: false})
	if err == nil || !strings.Contains(err.Error(), "OPSAGI_SANDBOX_NETWORK") {
		t.Fatalf("error = %v, want the network switch named before any run", err)
	}
}

func TestPreflightSandbox_RefusesAnImageOutsideTheAllowListWhenPullIsOff(t *testing.T) {
	t.Parallel()

	_, err := PreflightSandbox("alpine:latest", SandboxModeProbe, SandboxCapabilities{
		Pull:            false,
		AvailableImages: []string{"debian:latest", "postgres:16"},
	})
	if err == nil {
		t.Fatal("an image outside the allow list was accepted without pull rights")
	}
	for _, want := range []string{"alpine:latest", "OPSAGI_SANDBOX_PULL", "debian:latest"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err.Error(), want)
		}
	}
}

func TestPreflightSandbox_LeavesAnUnknownInventoryToTheHostCheck(t *testing.T) {
	t.Parallel()

	image, err := PreflightSandbox("alpine:latest", SandboxModeProbe, SandboxCapabilities{Pull: false})
	if err != nil {
		t.Fatalf("an unknown inventory was refused without asking the host: %v", err)
	}
	if image != "alpine:latest" {
		t.Errorf("image = %q, want it unchanged", image)
	}
}

func TestRunSandbox_RetriesShortWritesTwice(t *testing.T) {
	t.Parallel()

	attempts := 0
	client := &Client{runStdin: func(_ context.Context, _, _ string) (Result, error) {
		attempts++
		if attempts < 3 {
			return Result{}, errors.New("ssh: short write")
		}
		return Result{ExitCode: 0, Stdout: "ok"}, nil
	}}

	res, err := client.RunSandbox(t.Context(), "debian:latest", "echo ok", SandboxModeProbe)
	if err != nil {
		t.Fatalf("sandbox run: %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want the initial run plus two retries", attempts)
	}
	if res.Stdout != "ok" {
		t.Errorf("stdout = %q, want ok", res.Stdout)
	}
}

func TestRunSandbox_ReportsTimeoutAsADegradedFailure(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	client := &Client{runStdin: func(context.Context, string, string) (Result, error) {
		return Result{}, context.DeadlineExceeded
	}}

	_, err := client.RunSandbox(ctx, "debian:latest", "echo ok", SandboxModeProbe)
	var timeoutErr *SandboxTimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("error = %v, want SandboxTimeoutError", err)
	}
	for _, want := range []string{"ops_exec", "不要原样重试", "降级"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("timeout error %q does not mention %q", err.Error(), want)
		}
	}
}
