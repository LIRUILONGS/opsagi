package opsremote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// SandboxImageDefault is what the probe box runs unless the operator names
// another image. A stock Debian is enough for the box to be useful: it brings a
// shell and the /proc the box is pointed at, and the tools an operator adds to
// its own image are the tools the agent gets.
const SandboxImageDefault = "debian:latest"

// sandboxImagePullTimeout bounds one explicit image pull. A pull is allowed to
// take longer than a probe, but it must not inherit an unbounded request
// context: a hung registry or docker daemon would otherwise pin the whole run
// before the sandbox timeout is installed.
const sandboxImagePullTimeout = 10 * time.Minute

// SandboxMode is which shape the box takes. Both shapes leave the host as
// read-only as the mounts make it; they differ in whether the box can write its
// own layer and reach the network, which is what installing a tool needs.
type SandboxMode string

const (
	// SandboxModeProbe reads and nothing else: no network, read-only root.
	SandboxModeProbe SandboxMode = "probe"
	// SandboxModeWorkshop is the same box with a writable layer and egress, so the
	// agent installs the tool it decided it needs instead of the operator
	// pre-deciding a toolbox image. The host stays read-only either way.
	SandboxModeWorkshop SandboxMode = "workshop"
)

// SandboxCapabilities is the operator's switch state for the sandbox.
type SandboxCapabilities struct {
	Network         bool
	Pull            bool
	AvailableImages []string
}

// PreflightSandbox refuses what can be decided without the host. An empty
// AvailableImages list means the local inventory is unknown, so the image check
// stays in EnsureSandboxImage where the host can answer it.
func PreflightSandbox(image string, mode SandboxMode, caps SandboxCapabilities) (string, error) {
	image, err := ValidateSandboxImage(image)
	if err != nil {
		return "", err
	}
	if err := ValidateSandboxMode(mode); err != nil {
		return "", err
	}

	if mode == SandboxModeWorkshop && !caps.Network {
		return "", fmt.Errorf("作业形状需要出网，而操作员没有放开（OPSAGI_SANDBOX_NETWORK=false）：用 ask 申请安装，或继续用 probe 形状")
	}
	if !caps.Pull && len(caps.AvailableImages) > 0 && !slices.Contains(caps.AvailableImages, image) {
		return "", fmt.Errorf("镜像 %s 不在目标机已知的本地镜像白名单里，而操作员没有放开拉取（OPSAGI_SANDBOX_PULL=false）；可用的是：%s",
			image, strings.Join(caps.AvailableImages, ", "))
	}

	return image, nil
}

// sandboxFlags are the guarantee. Read-only on the host is a property of the
// mounts and the dropped capabilities, not of the script: /proc and /sys are
// bound read-only, every capability is gone, and the host pid namespace is not
// joined, so a pid that is visible under /host/proc cannot be signalled.
// --pull=never keeps a run from fetching an image implicitly: the pull switch
// is honoured once, before the run, by EnsureSandboxImage.
const sandboxFlags = "docker run --rm -i" +
	" --pull=never" +
	" --cap-drop=ALL --security-opt=no-new-privileges" +
	" --pids-limit=256 --cpus=1" +
	" -v /proc:/host/proc:ro -v /sys:/host/sys:ro"

// sandboxProbeFlags make the box unable to write even its own layer.
const sandboxProbeFlags = " --network=none --read-only --memory=256m"

// sandboxWorkshopFlags give the box a writable layer and egress. The memory
// ceiling is higher because installing packages is not a read, and setuid/setgid
// come back because apt drops privileges to _apt before fetching and dies with
// "setgroups 0 failed" without them. Neither capability reaches the host: the
// mounts stay read-only and the host pid namespace is still not joined.
const sandboxWorkshopFlags = " --memory=512m --cap-add=SETUID --cap-add=SETGID"

// sandboxScriptPath is where the box reads the script from, via -i and sh -s.
const sandboxScriptPath = "sh -s"

var sandboxImagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*$`)

// SandboxCommand is the remote command line for one run: fixed flags for the
// mode, a validated image name, and nothing the agent wrote. The script travels
// on stdin, so no amount of quoting in it can reach the shell that starts docker.
func SandboxCommand(image string, mode SandboxMode) (string, error) {
	return sandboxCommandNamed(image, "", mode)
}

// ValidateSandboxMode reports whether the shape exists, so a caller can refuse
// a request before it opens a connection or pulls an image for a box it is
// never going to run.
func ValidateSandboxMode(mode SandboxMode) error {
	switch mode {
	case "", SandboxModeProbe, SandboxModeWorkshop:
		return nil
	default:
		return fmt.Errorf("未知的采集容器形状 %q：只能是 %s 或 %s", mode, SandboxModeProbe, SandboxModeWorkshop)
	}
}

// sandboxCommandNamed adds a name, which is how a run that outlived its timeout
// is found again and removed: killing the ssh session leaves the container
// running whatever the script started.
func sandboxCommandNamed(image, name string, mode SandboxMode) (string, error) {
	if image == "" {
		image = SandboxImageDefault
	}

	if err := ValidateSandboxMode(mode); err != nil {
		return "", err
	}

	shape := sandboxProbeFlags
	if mode == SandboxModeWorkshop {
		shape = sandboxWorkshopFlags
	}

	named := ""
	if name != "" {
		named = " --name " + name
	}

	return sandboxFlags + shape + named + " " + image + " " + sandboxScriptPath, nil
}

// sandboxName is the name a probe container gets. Random rather than derived from
// the call, so two flows probing one host cannot collide on it.
func sandboxName() string {
	suffix := sandboxSuffix()
	if suffix == "" {
		return ""
	}

	return "opsagi-probe-" + suffix
}

// sandboxSuffix is the random tail shared by every container this package names,
// so cleanup can kill a run by name without knowing which tool started it.
func sandboxSuffix() string {
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return ""
	}

	return hex.EncodeToString(suffix)
}

// ValidateSandboxImage refuses a name that is not a name. Which image to run is
// the agent's decision, so this checks the shape and nothing else: whether the
// image exists, and whether pulling it is allowed, is a question about the host.
func ValidateSandboxImage(image string) (string, error) {
	if image == "" {
		image = SandboxImageDefault
	}

	if !sandboxImagePattern.MatchString(image) {
		return "", fmt.Errorf("镜像名 %q 含不允许的字符", image)
	}

	return image, nil
}

// imageRefusal decides whether an image may be used on this host. Pulling writes
// to the target, so it is the operator's call; when pulling is not allowed the
// image has to be there already, and the refusal names what is.
func imageRefusal(image string, present, pull bool, available []string) error {
	if present || pull {
		return nil
	}

	if len(available) == 0 {
		return fmt.Errorf("镜像 %s 不在目标机上，而操作员没有放开拉取（OPSAGI_SANDBOX_PULL=false）；目标机上也没有可用的镜像", image)
	}

	return fmt.Errorf("镜像 %s 不在目标机上，而操作员没有放开拉取（OPSAGI_SANDBOX_PULL=false）；目标机上可用的是：%s",
		image, strings.Join(available, ", "))
}

// dockerDenied reports a docker command that failed because the account may not
// talk to the daemon, rather than because the daemon answered. The two are read
// differently: a host with twenty-six images and an account outside the docker
// group is not a host without images, and telling the agent it has none sends it
// down a path that cannot succeed.
func dockerDenied(stderr string) bool {
	return errors.Is(dockerFailure(stderr), ErrDockerPermission)
}

func dockerUnreachable(stderr string) bool {
	return errors.Is(dockerFailure(stderr), ErrDockerUnreachable)
}

// permissionRefusal names the account as the cause, so the operator fixes the
// group rather than the pull switch.
func permissionRefusal(image string) error {
	return fmt.Errorf("读不到目标机上的 docker：运行探测的账号没有 docker 权限，"+
		"所以无法判断镜像 %s 是否可用。把该账号加入 docker 组，或改用带 docker 权限的账号；"+
		"这不是拉取开关（OPSAGI_SANDBOX_PULL）的问题", image)
}

func daemonRefusal(image string) error {
	return fmt.Errorf("连不上目标机上的 dockerd：Docker 守护进程未运行或 socket 不可用，"+
		"所以无法判断镜像 %s 是否可用。先确认 docker.service 状态；这不是拉取开关（OPSAGI_SANDBOX_PULL）的问题", image)
}

// EnsureSandboxImage is imageRefusal with the host asked first, so the agent
// learns what it may use instead of guessing until one works.
func (c *Client) EnsureSandboxImage(ctx context.Context, image string, pull bool) error {
	image, err := ValidateSandboxImage(image)
	if err != nil {
		return err
	}

	// The probe keeps its stderr. Discarding it is what made a daemon the account
	// may not reach indistinguishable from an image that is simply absent.
	probe := "docker image inspect " + image + " --format '{{.Id}}' 2>/tmp/opsagi-probe-$$.err && echo present || " +
		"{ echo absent; cat /tmp/opsagi-probe-$$.err >&2; rm -f /tmp/opsagi-probe-$$.err; }"
	res, err := c.RunCtx(ctx, probe)
	if err != nil {
		return fmt.Errorf("检查镜像 %s 失败：%w", image, err)
	}

	if strings.Contains(res.Stdout, "present") {
		return nil
	}

	if dockerDenied(res.Stderr) {
		return permissionRefusal(image)
	}
	if dockerUnreachable(res.Stderr) {
		return daemonRefusal(image)
	}

	listed, err := c.RunCtx(ctx, "docker images --format '{{.Repository}}:{{.Tag}}' | head -8")
	if err != nil {
		return fmt.Errorf("列出目标机镜像失败：%w", err)
	}

	// A denied daemon answers nothing on stdout and the reason on stderr; reading
	// that as an empty image list is the mistake this checks for.
	if dockerDenied(listed.Stderr) {
		return permissionRefusal(image)
	}
	if dockerUnreachable(listed.Stderr) {
		return daemonRefusal(image)
	}

	available := make([]string, 0, 8)
	for _, line := range strings.Split(listed.Stdout, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && trimmed != "<none>:<none>" {
			available = append(available, trimmed)
		}
	}

	if !pull {
		return imageRefusal(image, false, false, available)
	}

	pullCtx, cancelPull := context.WithTimeout(ctx, sandboxImagePullTimeout)
	defer cancelPull()
	pulled, err := c.Run(pullCtx, "docker pull -q "+image+" 2>&1")
	if err != nil {
		return fmt.Errorf("拉取镜像 %s 失败：%w", image, err)
	}
	if pulled.ExitCode != 0 {
		output := strings.TrimSpace(pulled.Stdout + "\n" + pulled.Stderr)
		if dockerDenied(output) {
			return permissionRefusal(image)
		}
		if dockerUnreachable(output) {
			return daemonRefusal(image)
		}
		return fmt.Errorf("拉取镜像 %s 失败（退出码 %d）：%s", image, pulled.ExitCode, output)
	}

	return nil
}

const (
	sandboxShortWriteRetries = 2
	sandboxRetryBaseDelay    = 200 * time.Millisecond
)

// SandboxTimeoutError marks a run that consumed its deadline. Retrying the
// same script only spends the caller's budget, so the message names the
// read-only catalogue as the fallback path instead of inviting another run.
type SandboxTimeoutError struct {
	Image string
	Mode  SandboxMode
	Err   error
}

func (e *SandboxTimeoutError) Error() string {
	return fmt.Sprintf("采集容器执行超时（镜像 %s，形状 %s，原因：%v）：高负载下容器启动可能变慢，不要原样重试；"+
		"改用 ops_exec 的只读采集命令完成本次证据采集（降级路径），或由操作员提高沙箱超时", e.Image, e.Mode, e.Err)
}

func (e *SandboxTimeoutError) Unwrap() error { return e.Err }

func isShortWrite(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "short write")
}

func (c *Client) cleanupSandbox(name string) {
	if name == "" || c.client == nil {
		return
	}

	cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, _ = c.Run(cleanup, "docker kill "+name+" >/dev/null 2>&1; docker rm -f "+name+" >/dev/null 2>&1")
}

// RunSandbox runs one script inside the box on the target. A run that outlives
// its deadline is removed rather than left sampling: a script that watches
// forever would keep costing the host it is watching. Transient short writes
// are retried twice with exponential backoff before they reach the caller.
func (c *Client) RunSandbox(ctx context.Context, image, script string, mode SandboxMode) (Result, error) {
	if _, err := sandboxCommandNamed(image, "", mode); err != nil {
		return Result{}, err
	}

	run := c.runStdin
	if run == nil {
		run = c.RunStdin
	}

	var res Result
	var runErr error
	lastName := ""

retry:
	for attempt := 0; attempt <= sandboxShortWriteRetries; attempt++ {
		name := sandboxName()
		command, err := sandboxCommandNamed(image, name, mode)
		if err != nil {
			return Result{}, err
		}
		lastName = name

		res, runErr = run(ctx, command, script)
		if runErr == nil || !isShortWrite(runErr) || ctx.Err() != nil {
			break
		}

		c.cleanupSandbox(name)
		if attempt == sandboxShortWriteRetries {
			break
		}

		select {
		case <-time.After(sandboxRetryBaseDelay << attempt):
		case <-ctx.Done():
			runErr = ctx.Err()
			break retry
		}
	}

	if runErr != nil && ctx.Err() != nil {
		c.cleanupSandbox(lastName)
	}
	if runErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return res, &SandboxTimeoutError{Image: image, Mode: mode, Err: runErr}
	}

	return res, runErr
}

// SandboxProbe is the first call of every host-resource task: what the box can
// see of the host, in one round trip. Tooling on the host itself is a question
// for the fixed catalogue (file_stat on an absolute path), because nothing on
// the host is mounted except /proc and /sys.
const SandboxProbe = `echo "== kernel"; cat /host/proc/sys/kernel/osrelease
echo "== init"; cat /host/proc/1/comm
echo "== pressure"; for f in cpu io memory; do printf "%s: " "$f"; head -1 /host/proc/pressure/$f 2>/dev/null || echo "unavailable"; done
echo "== perf_event_paranoid"; cat /host/proc/sys/kernel/perf_event_paranoid 2>/dev/null || echo "unavailable"
echo "== procs"; ls /host/proc | grep -c "^[0-9]"
echo "== load"; cat /host/proc/loadavg`
