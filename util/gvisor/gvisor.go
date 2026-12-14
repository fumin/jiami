// Package gvisor runs a gVisor sentry.
//
// Security layers starting from the outermost:
//   - Pasta, reads layer-2 ethernet network packets from the network interface
//     `vout` and translates them into layer-4 TCP/UDP packets which are sent to
//     the external internet through the host's network interface `eth0`.
//     Without root privileges, layer-4 packets are the only thing accepted by
//     `eth0`. This explains why Pasta is needed in our rootless solution here.
//   - An outer network namespace, created by Pasta. This namespace contains
//     firewall rules that allow only packets to the external internet and blocks
//     everything to LAN, thus achieving network isolation.
//   - An inner network namespace, where both the network interface `vin` and
//     runsc's sentry reside. This inner namespace is separated from the outer
//     namespace where the aforementioned firewall resides. This ensures that the
//     firewall cannot be edited by a guest who escapes gVisor into the sentry.
//   - gVisor and its sentry started by runsc. gVisor uses its own network stack
//     which prevents guests from exploiting bugs in Linux's networking code.
package gvisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/pkg/errors"

	"github.com/fumin/jiami/util"
)

const (
	// Settings in pasta's network namespace.
	nsIfname = "eth0"
	nsAddr4  = "10.255.255.2"
	nsGw4    = "10.255.255.1"
	nsAddr6  = "fc00::2"
	nsGw6    = "fc00::1"

	// Settings for the veth network interface pair between pasta's network namespace (out) and runsc's (in).
	vethOut      = "vout"
	vethIn       = "vin"
	vethOutAddr4 = "10.255.254.1"
	vethInAddr4  = "10.255.254.2"
	vethOutAddr6 = "fd00::1"
	vethInAddr6  = "fd00::2"
	// File descriptors through which the inner script reaches pasta's network namespace and its own.
	pastaNsFd = 3
	innerNsFd = 4

	// Binaries used.
	pastaBin    = "pasta"
	slirpBin    = "slirp4netns"
	runscBin    = "runsc"
	ipBin       = "/usr/bin/ip"
	unshareBin  = "/usr/bin/unshare"
	nsenterBin  = "/usr/bin/nsenter"
	ncBin       = "/usr/bin/nc"
	sleepBin    = "/usr/bin/sleep"
	readlinkBin = "/usr/bin/readlink"
	setprivBin  = "/usr/bin/setpriv"
	mountBin    = "/usr/bin/mount"
	tcBin       = "/usr/sbin/tc"
	shBin       = "/bin/sh"
	envBin      = "/usr/bin/env"
)

// Config configures a sandbox.
type Config struct {
	// Root is a host directory used as the sandbox's root filesystem.
	Root string
	// Mounts are mounted on top of Root.
	Mounts []specs.Mount
	// Blocked are destination ranges the sandbox cannot connect to.
	Blocked []string

	// CPUQuota is the percentage of one CPU.
	CPUQuota int
	// MemoryMax is the maximum memory in bytes.
	MemoryMax uint64
	// TasksMax is the maximum number of threads.
	TasksMax int
	// NetRate is the maximum network speed in bits per second.
	NetRate int

	// User is the user of processes run by Sandbox.Exec.
	User specs.User
	// Cwd is the working directory of processes run by Sandbox.Exec.
	Cwd string
	// Env is the environment of processes run by Sandbox.Exec.
	Env []string
}

// DefaultConfig returns a default Config.
func DefaultConfig(root string) Config {
	entries, err := os.ReadDir(filepath.Join(root, "home"))
	if err != nil {
		panic(fmt.Sprintf("%+v", err))
	}
	username := entries[0].Name()

	return Config{
		Root: root,
		Mounts: []specs.Mount{
			{Destination: "/home/" + username, Type: "tmpfs", Source: "tmpfs", Options: []string{"mode=0750", "uid=1000", "gid=1000"}},
			{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"mode=1777"}},
		},
		// Local area networks, plus IPv6 ranges that can lead to them.
		Blocked: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16", "192.0.0.0/24", "fc00::/7", "fe80::/10", "::ffff:0:0/96", "64:ff9b:1::/48"},

		MemoryMax: 64 << 20,
		CPUQuota:  200,
		TasksMax:  256,
		NetRate:   4_000_000,

		User: specs.User{UID: 1000, GID: 1000},
		Cwd:  "/home/" + username,
		Env: []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"TERM=xterm-256color",
			"VIMINIT=set nocompatible ruler showmode laststatus=2",
		},
	}
}

// Run runs the sandbox until its main process exits or ctx is done.
func Run(ctx context.Context, dir string, cfg Config, started func()) error {
	// Create the listener that will be notified when runsc has started.
	poststart, err := NewPoststartListener(dir)
	if err != nil {
		return errors.Wrap(err, "")
	}
	defer poststart.Close()

	// Create command arguments.
	args, unit, err := MakeArgs(dir, cfg, poststart.Socket(), false)
	if err != nil {
		return errors.Wrap(err, "")
	}

	// Create cmd so that the entire process tree is killed once we exit.
	// This is done by setting Pdeathsig which kills our direct child.
	// makePidnsArgs then makes sure all descendants are killed by making
	// that child PID 1.
	runCtx, cancelCmd := context.WithCancel(ctx)
	defer cancelCmd()
	cmd := exec.CommandContext(runCtx, args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	stderrBuf := util.NewTailBuffer(4096)
	cmd.Stderr = stderrBuf
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return errors.Wrap(err, strings.Join(cmd.Args, " "))
	}

	// Wait on cmd in the background.
	poststartCtx, cancelPoststart := context.WithCancel(ctx)
	defer cancelPoststart()
	cmdErrChan := make(chan error, 1)
	go func() {
		cmdErrChan <- cmd.Wait()
		cancelPoststart()
	}()

	// Wait for the poststart hook.
	poststartErr := poststart.Listen(poststartCtx)
	if poststartErr != nil {
		cancelCmd() // cmd no longer needs to run if poststart fails
	} else {
		started()
	}

	// Collect cmd's exit information.
	runErr := <-cmdErrChan
	// Clean up systemd.
	systemdRes, err := systemdCleanup(unit)
	if err != nil {
		return errors.Wrap(err, "")
	}

	// Report errors.
	//
	// runsc was asked to stop, and has stopped.
	if ctx.Err() != nil {
		return nil
	}
	// runsc got OOM killed.
	if systemdRes == "oom-kill" {
		return errors.Errorf("sandbox killed for exceeding MemoryMax=%d", cfg.MemoryMax)
	}
	// runsc's poststart hook failed, and not because runsc exited early.
	// This comes before the runErr check because runErr is always not nil
	// due to cancelCmd being called.
	if poststartErr != nil && !errors.Is(poststartErr, context.Canceled) {
		return errors.Wrap(poststartErr, "")
	}
	// runsc itself failed.
	if runErr != nil {
		return errors.Wrapf(runErr, "%s\nstderr: %s", strings.Join(cmd.Args, " "), stderrBuf)
	}
	if poststartErr != nil {
		return errors.Errorf("poststart hook did not run")
	}
	return nil
}

func MakeArgs(dir string, cfg Config, poststart string, systemdCollect bool) ([]string, string, error) {
	if err := addNeededMounts(&cfg, dir); err != nil {
		return nil, "", errors.Wrap(err, "")
	}

	// Create command arguments.
	id := filepath.Base(dir)
	runscArgs, err := makeRunscArgs(id, dir, poststart, cfg)
	if err != nil {
		return nil, "", errors.Wrap(err, "")
	}
	pastaArgs, err := makePastaArgs(cfg.Blocked, cfg.NetRate, runscArgs)
	if err != nil {
		return nil, "", errors.Wrap(err, "")
	}
	rootMountArgs := makeRootMountArgs(cfg.Root, bundleRoot(dir), pastaArgs)

	// Make sure all descendent processes are killed when parent exits.
	unit := id + ".scope"
	args := append(makeSystemdArgs(unit, cfg, systemdCollect), makePidnsArgs()...)
	args = append(args, rootMountArgs...)

	return args, unit, nil
}

func makeSystemdArgs(unit string, cfg Config, collect bool) []string {
	args := []string{
		"systemd-run", "--user", "--scope", "--quiet",
		"--unit=" + unit,
		"-p", fmt.Sprintf("MemoryMax=%d", cfg.MemoryMax),
		"-p", "MemorySwapMax=0",
		"-p", fmt.Sprintf("CPUQuota=%d%%", cfg.CPUQuota),
		"-p", fmt.Sprintf("TasksMax=%d", cfg.TasksMax),
	}
	if collect {
		args = append(args, "--collect")
	}
	return args
}

// systemdCleanup returns the result of unit, such as "success" or "oom-kill".
func systemdCleanup(unit string) (string, error) {
	out, err := exec.Command("systemctl", "--user", "show", "--property=Result", "--value", unit).Output()
	if err != nil {
		return "", errors.Wrap(err, "")
	}
	result := strings.TrimSpace(string(out))

	if result != "success" {
		// Clean up data held by systemd about the failed unit.
		if out, err := exec.Command("systemctl", "--user", "reset-failed", unit).CombinedOutput(); err != nil {
			return "", errors.Wrap(err, string(out))
		}
	}
	return result, nil
}

// makePidnsArgs returns a command that runs whatever follows as PID 1.
// This is achieved by creating a new PID namespace.
// When a PID 1 process of a namespace dies, the kernel kills all process of that namespace.
func makePidnsArgs() []string {
	return []string{
		unshareBin,
		// Creating a PID namespace without root requires a user namespace.
		"--user", "--map-current-user",
		// Create a PID namespace.
		"--pid",
		// Ensure child process is killed when unshare dies.
		"--kill-child",
		// Mount /proc as some processes need this, such as https://passt.top/
		"--mount-proc",
		"--"}
}

// makeRootMountArgs returns a command that mounts root read-only at rootMount,
// in a new mount namespace, then runs cmd without capabilities.
// This ensures root is always read-only.
func makeRootMountArgs(root, rootMount string, cmd []string) []string {
	quoted := make([]string, len(cmd))
	for i, arg := range cmd {
		quoted[i] = shellQuote(arg)
	}
	script := strings.Join([]string{
		"set -eu",
		mountBin + " --bind -o ro " + shellQuote(root) + " " + shellQuote(rootMount),
		// Drop the capabilities kept for mount, so that cmd runs without any.
		"exec " + setprivBin + " --inh-caps=-all --ambient-caps=-all -- " + strings.Join(quoted, " "),
	}, "\n")
	return []string{
		unshareBin,
		// Keep the capabilities granted in the new user namespace across exec, as mount requires them.
		"--user", "--map-current-user", "--keep-caps",
		"--mount",
		"--",
		shBin, "-c", script}
}

// makeTrafficControlArgs sets up network traffic control.
// This is just a standby workaround, in case there're pasta issues like:
// https://bugs.passt.top/show_bug.cgi?id=229
func makeTrafficControlArgs(netRate int, cmd []string) []string {
	if netRate <= 0 {
		return cmd
	}
	const (
		tap = "tap0" // created by slirp4netns
		// ifb receives tap's ingress, so that downloads can be shaped
		ifb = "ifb0"
	)

	// Wait for slirp4netns to configure tap.
	inner := []string{
		"set -eu",
		"i=0",
		fmt.Sprintf(`until [ -n "$(%s -4 -o addr show dev %s 2>/dev/null)" ]; do`, ipBin, tap),
		`	i=$((i+1)); if [ $i -gt 200 ]; then echo "` + tap + ` not configured" >&2; exit 1; fi; sleep 0.05`,
		"done",
	}
	// Shape upload traffic, which leaves through tap's egress.
	inner = append(inner, qdiscCmds(tap, netRate)...)
	// Redirect tap's ingress to ifb, so that downloads can be shaped.
	inner = append(inner,
		fmt.Sprintf("%s link add %s type ifb", ipBin, ifb),
		fmt.Sprintf("%s link set %s up", ipBin, ifb),
		fmt.Sprintf("%s qdisc add dev %s handle ffff: ingress", tcBin, tap),
		fmt.Sprintf("%s filter add dev %s parent ffff: matchall action mirred egress redirect dev %s", tcBin, tap, ifb),
	)
	inner = append(inner, qdiscCmds(ifb, netRate)...)
	// Run subsequent commands after traffic control has been set up.
	quoted := make([]string, len(cmd))
	for i, arg := range cmd {
		quoted[i] = shellQuote(arg)
	}
	inner = append(inner,
		"exec "+setprivBin+" --inh-caps=-all --ambient-caps=-all -- "+strings.Join(quoted, " "),
	)

	outer := []string{
		"set -eu",
		// The namespace runs the inner script, and keeps its PID, as unshare does not fork.
		unshareBin + " --user --map-current-user --keep-caps --net -- " + shBin + " -c " + shellQuote(strings.Join(inner, "\n")) + " &",
		"ns=$!",
		// Wait for unshare to create the namespace, as slirp4netns would otherwise join ours, and fail.
		"i=0",
		`until [ "$(` + readlinkBin + ` /proc/$ns/ns/net)" != "$(` + readlinkBin + ` /proc/self/ns/net)" ]; do`,
		`	i=$((i+1)); if [ $i -gt 1000 ]; then echo "network namespace not created" >&2; exit 1; fi; sleep 0.01`,
		"done",
		slirpBin + " --configure --enable-ipv6 --disable-host-loopback --enable-seccomp $ns " + tap + " >/dev/null &",
		"slirp=$!",
		"status=0",
		"wait $ns || status=$?",
		"kill $slirp",
		"exit $status",
	}
	return []string{shBin, "-c", strings.Join(outer, "\n")}
}

// qdiscCmds limits egress traffic from dev to rate in bits per second.
func qdiscCmds(dev string, rate int) []string {
	return []string{
		fmt.Sprintf("%s qdisc add dev %s root handle 1: htb default 1", tcBin, dev),
		fmt.Sprintf("%s class add dev %s parent 1: classid 1:1 htb rate %dbit", tcBin, dev, rate),
		fmt.Sprintf("%s qdisc add dev %s parent 1:1 sfq perturb 10", tcBin, dev),
	}
}

func makePastaArgs(blocked []string, netRate int, runcmd []string) ([]string, error) {
	script, err := pastaScript(blocked, netRate, runcmd)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	pastaArgs := []string{
		pastaBin, "--foreground", "--quiet",
		// Bring up the tap network interface.
		"--config-net",
		// No inbound port forwarding.
		"--tcp-ports", "none", "--udp-ports", "none",
		// Namespace's localhost and gateway address do not reach host.
		"--tcp-ns", "none", "--udp-ns", "none", "--no-map-gw",
		// Turn off unneeded stuff, similar to nsjail.
		"--no-dhcp", "--no-dhcpv6", "--no-ra", "--dns", "none",
		// Pin the names the setup script refers to.
		"--ns-ifname", nsIfname,
		// Addresses of the container.
		"--address", nsAddr4, "--gateway", nsGw4, "--netmask", "24",
		"--address", nsAddr6, "--gateway", nsGw6,
		"--", "/bin/sh", "-c", script}
	return pastaArgs, nil
}

func pastaScript(blocked []string, netRate int, cmd []string) (string, error) {
	lines := []string{
		"set -eu",
		ipBin + " -4 route flush table main",
	}

	// Add default routes *through* gateway, but ban traffic *to* gateway.
	lines = append(lines, []string{
		fmt.Sprintf(ipBin+" -4 route add default via %s dev %s onlink", nsGw4, nsIfname),
		fmt.Sprintf(ipBin+" -4 route add prohibit %s/32", nsGw4),
		ipBin + " -6 route flush table main",
		fmt.Sprintf(ipBin+" -6 route add default via %s dev %s onlink", nsGw6, nsIfname),
		fmt.Sprintf(ipBin+" -6 route add prohibit %s/128", nsGw6),
	}...)

	// Block traffic in the blocked list.
	for _, b := range blocked {
		prefix, err := netip.ParsePrefix(b)
		if err != nil {
			return "", errors.Wrap(err, "")
		}
		if prefix.Addr().Is4() {
			lines = append(lines, fmt.Sprintf(ipBin+" -4 route add prohibit %s", prefix))
		} else {
			lines = append(lines, fmt.Sprintf(ipBin+" -6 route add prohibit %s", prefix))
		}
	}

	// Forward traffic from vethIn to vethOut.
	lines = append(lines, []string{
		"echo 1 > /proc/sys/net/ipv4/ip_forward",
		"echo 1 > /proc/sys/net/ipv6/conf/all/forwarding",
		fmt.Sprintf(ipBin+" link add %s type veth peer name %s", vethOut, vethIn),
		fmt.Sprintf(ipBin+" -4 addr add %s/30 dev %s", vethOutAddr4, vethOut),
		fmt.Sprintf(ipBin+" -6 addr add %s/64 dev %s nodad", vethOutAddr6, vethOut),
		fmt.Sprintf(ipBin+" link set %s up", vethOut),
	}...)
	// Prevent address spoofing by ensuring source is vethInAddr.
	lines = append(lines, []string{
		fmt.Sprintf(ipBin+" -4 rule add pref 100 iif %s from %s/32 lookup main", vethOut, vethInAddr4),
		fmt.Sprintf(ipBin+" -4 rule add pref 101 iif %s prohibit", vethOut),
		fmt.Sprintf(ipBin+" -6 rule add pref 100 iif %s from %s/128 lookup main", vethOut, vethInAddr6),
		fmt.Sprintf(ipBin+" -6 rule add pref 101 iif %s prohibit", vethOut),
	}...)

	// Limit network speed.
	if netRate > 0 {
		// Uploads, vethOut ingress, nsIfname egress.
		lines = append(lines, qdiscCmds(nsIfname, netRate)...)
		// Downloads, nsIfname ingress, vethOut egress.
		lines = append(lines, qdiscCmds(vethOut, netRate)...)
	}

	// Run the inner script in a new network namespace, with pasta's
	// namespace opened as file descriptor pastaNsFd.
	lines = append(lines,
		fmt.Sprintf("exec %d</proc/self/ns/net", pastaNsFd),
		"exec "+unshareBin+" --net -- /bin/sh -c "+shellQuote(innerScript(cmd)))

	return strings.Join(lines, "\n") + "\n", nil
}

// innerScript returns a script that sets up the inner network namespace, then runs cmd.
func innerScript(cmd []string) string {
	lines := []string{
		"set -eu",
		fmt.Sprintf("exec %d</proc/self/ns/net", innerNsFd),
		// nsenter enters pasta's namespace, and ip receives this
		// namespace as an inherited file.
		fmt.Sprintf("%s --net=/proc/self/fd/%d %s link set %s netns /proc/self/fd/%d", nsenterBin, pastaNsFd, ipBin, vethIn, innerNsFd),
		// Close the file descriptors pastaNsFd and innerNsFd.
		// This ensures runsc never touches pasta's network namespace.
		fmt.Sprintf("exec %d<&- %d<&-", pastaNsFd, innerNsFd),
	}

	// Set up the inner network namespace.
	lines = append(lines, []string{
		ipBin + " link set lo up",
		fmt.Sprintf(ipBin+" -4 addr add %s/30 dev %s", vethInAddr4, vethIn),
		fmt.Sprintf(ipBin+" -6 addr add %s/64 dev %s nodad", vethInAddr6, vethIn),
		fmt.Sprintf(ipBin+" link set %s up", vethIn),
		fmt.Sprintf(ipBin+" -4 route add default via %s", vethOutAddr4),
		fmt.Sprintf(ipBin+" -6 route add default via %s", vethOutAddr6),
	}...)

	// Run cmd in the inner network namespace.
	quoted := make([]string, len(cmd))
	for i, arg := range cmd {
		quoted[i] = shellQuote(arg)
	}
	lines = append(lines, "exec "+strings.Join(quoted, " "))

	return strings.Join(lines, "\n") + "\n"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func makeRunscArgs(id, dir, poststartSock string, cfg Config) ([]string, error) {
	// The OCI bundle, with config.json and the root filesystem.
	// https://github.com/opencontainers/runtime-spec/blob/main/runtime.md
	bundle := filepath.Join(dir, "bundle")

	if err := writeSpec(bundle, newSpec(cfg, poststartSock)); err != nil {
		return nil, errors.Wrap(err, "")
	}

	runscArgs := []string{runscBin,
		"--root", statePath(dir),
		// Writes to the root filesystem and bind mounts go to memory, never to the host.
		"--overlay2", "all:memory",
		// Honor SUID/SGID bits, so that su can switch to root.
		"--allow-suid",
		"--network=sandbox",
		// Without root, runsc cannot create cgroups.
		"--ignore-cgroups",
		"run", "--bundle", bundle, id}
	return runscArgs, nil
}

func newSpec(cfg Config, poststartSock string) *specs.Spec {
	// Add capabilities so that user in container can run the `su` command.
	capabilities := &specs.LinuxCapabilities{
		Bounding: []string{"CAP_SETUID", "CAP_SETGID"}}

	// runsc is being run in pasta's user namespace,
	// thus the effective UID/GID mapping the sentry's uid_map is 0.
	// For more info, see the section "Configuring the OCI Spec" in
	// https://gvisor.dev/docs/user_guide/rootless/
	const effectiveHostID = 0
	linux := &specs.Linux{
		Namespaces: []specs.LinuxNamespace{
			{Type: specs.UserNamespace},
			// runsc's own network namespace, which has the inner end of the veth pair.
			{Type: specs.NetworkNamespace, Path: "/proc/self/ns/net"},
		},
		UIDMappings: []specs.LinuxIDMapping{{ContainerID: 0, HostID: effectiveHostID, Size: 1}},
		GIDMappings: []specs.LinuxIDMapping{{ContainerID: 0, HostID: effectiveHostID, Size: 1}},
	}

	spec := &specs.Spec{
		Version: specs.Version,
		Process: &specs.Process{
			Args:         []string{sleepBin, "infinity"},
			User:         cfg.User,
			Env:          cfg.Env,
			Cwd:          cfg.Cwd,
			Capabilities: capabilities,
		},
		Root:     &specs.Root{Path: "rootfs"},
		Hostname: "sandbox",
		Mounts:   cfg.Mounts,
		Linux:    linux,
	}

	if poststartSock != "" {
		notifySock := specs.Hook{
			Path:    ncBin,
			Args:    []string{ncBin, "-U", poststartSock},
			Timeout: new(10), // seconds
		}
		spec.Hooks = &specs.Hooks{Poststart: []specs.Hook{notifySock}}
	}

	return spec
}

func writeSpec(bundle string, s *specs.Spec) error {
	b, err := json.MarshalIndent(s, "", "\t")
	if err != nil {
		return errors.Wrap(err, "")
	}
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), b, 0644); err != nil {
		return errors.Wrap(err, "")
	}
	return nil
}

func addNeededMounts(cfg *Config, dir string) error {
	if err := os.MkdirAll(bundleRoot(dir), 0755); err != nil {
		return errors.Wrap(err, "")
	}
	mounts := filepath.Join(dir, "mounts")
	if err := os.MkdirAll(mounts, 0755); err != nil {
		return errors.Wrap(err, "")
	}

	resolv := filepath.Join(mounts, "resolv.conf")
	if err := os.WriteFile(resolv, []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0644); err != nil {
		return errors.Wrap(err, "")
	}
	cfg.Mounts = append(cfg.Mounts, specs.Mount{Destination: "/etc/resolv.conf", Type: "bind", Source: resolv, Options: []string{"bind"}})

	return nil
}

func bundleRoot(dir string) string {
	return filepath.Join(dir, "bundle", "rootfs")
}

func statePath(dir string) string {
	return filepath.Join(dir, "state")
}
