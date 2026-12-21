package opsremote

import (
	"errors"
	"strings"
	"testing"
)

func TestSystemCommand_PinsTheCLocaleForMemory(t *testing.T) {
	t.Parallel()

	if !strings.Contains(systemCommand, "LC_ALL=C free -m") {
		t.Fatalf("system probe does not pin the C locale for free -m: %s", systemCommand)
	}
}

func TestSystemCommand_ExcludesTheCollectorAndSandboxCPUNoise(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"awk -v self=$$", "docker", "containerd", "docker-proxy"} {
		if !strings.Contains(systemCommand, want) {
			t.Errorf("system probe does not exclude %q from the CPU sample: %s", want, systemCommand)
		}
	}
}

func TestSystemCommand_SamplesEveryCPUNotOnlyTheAggregate(t *testing.T) {
	t.Parallel()

	if !strings.Contains(systemCommand, "grep '^cpu' /proc/stat") {
		t.Fatalf("system probe only samples the aggregate CPU line: %s", systemCommand)
	}
}

func TestContainersCommand_KeepsStderrAndStateError(t *testing.T) {
	t.Parallel()

	for _, want := range []string{"docker ps -aq", "2>\"$err\"", "State.Error", "docker inspect",
		"HostConfig.LogConfig.Type", "LogPath"} {
		if !strings.Contains(containersCommand, want) {
			t.Errorf("container probe does not carry %q: %s", want, containersCommand)
		}
	}
	if strings.Contains(containersCommand, "2>/dev/null") {
		t.Error("container probe still discards the daemon's stderr, so a denial reads as no containers")
	}
}

func TestContainerProbeFailure_SeparatesPermissionUnreachableAndEmpty(t *testing.T) {
	t.Parallel()

	permission := Result{
		ExitCode: 1,
		Stderr:   "permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock",
	}
	if err := containerProbeFailure(permission); !errors.Is(err, ErrDockerPermission) {
		t.Errorf("permission error = %v, want ErrDockerPermission", err)
	}
	if err := containerProbeFailure(permission); err == nil || !strings.Contains(err.Error(), "docker group") {
		t.Errorf("permission error = %v, want an actionable docker group hint", err)
	}

	unreachable := Result{
		ExitCode: 1,
		Stderr:   "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
	}
	if err := containerProbeFailure(unreachable); !errors.Is(err, ErrDockerUnreachable) {
		t.Errorf("unreachable error = %v, want ErrDockerUnreachable", err)
	}
	if err := containerProbeFailure(unreachable); err == nil || errors.Is(err, ErrDockerPermission) {
		t.Errorf("unreachable error = %v, want it distinct from a permission denial", err)
	}

	if err := containerProbeFailure(Result{ExitCode: 0}); err != nil {
		t.Errorf("an empty successful listing was read as an error: %v", err)
	}
	if err := containerProbeFailure(Result{ExitCode: 1, Stderr: "docker ps exploded"}); err == nil {
		t.Error("an unexplained failure was accepted as no containers")
	}
}

func TestParseSystemSnapshot_RecordsMemoryErrorInsteadOfZero(t *testing.T) {
	t.Parallel()

	snap := parseSystemSnapshot("###opsagi:mem\n内存： 0 0 0 0 0 0\n")
	if snap.MemoryError == "" {
		t.Fatal("a zero total was stored without a memory error")
	}
	if !strings.Contains(snap.MemoryError, "total memory") {
		t.Errorf("memory error = %q, want it to name the invalid total", snap.MemoryError)
	}

	healthy := parseSystemSnapshot("###opsagi:mem\n内存： 1740 365 344 2 1030 1206\n")
	if healthy.MemoryError != "" {
		t.Errorf("a valid memory row produced error %q", healthy.MemoryError)
	}
	if healthy.Memory.TotalMB != 1740 {
		t.Errorf("memory total = %d, want 1740", healthy.Memory.TotalMB)
	}
}
