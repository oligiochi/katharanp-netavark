// Package attach holds what every driver needs to set up a container interface: the description of the
// interface and the helpers that run commands inside the network namespace of the container.
//
// netavark plugins run inside the rootless network namespace of Podman, and the namespace of the
// container is entered with nsenter. Sysctls in particular must be applied from outside: /proc/sys is
// read-only inside a rootless container.
package attach

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"
)

const (
	// waitTimeout is how long WaitForInterface waits for an interface to appear.
	waitTimeout = 2 * time.Second
	// waitInterval is the pause between two checks.
	waitInterval = 50 * time.Millisecond
	// operStateTimeout and operStateInterval bound and pace WaitForOperState.
	operStateTimeout  = 500 * time.Millisecond
	operStateInterval = 5 * time.Millisecond
)

// Interface is a container interface to attach to a collision domain.
type Interface struct {
	NetnsPath   string            // network namespace of the container (argument of setup)
	ContainerID string            // id of the container, unique together with Name
	Name        string            // interface name inside the container, e.g. eth1
	MAC         string            // static MAC address, empty for a random one
	Sysctls     map[string]string // per-interface sysctls, already resolved (no prefix, no IFNAME)
}

// RunInNetns runs a command inside a network namespace and returns its stdout. It is a variable so that
// tests can replace it.
// On failure, the error includes the command stderr, which is what the user ends up seeing.
var RunInNetns = func(netnsPath string, args ...string) (string, error) {
	return runInNetns(netnsPath, "", args...)
}

// RunInNetnsStdin is RunInNetns for a command that reads its standard input (ip -batch -). It is a variable
// so that tests can replace it.
var RunInNetnsStdin = func(netnsPath string, stdin string, args ...string) (string, error) {
	return runInNetns(netnsPath, stdin, args...)
}

func runInNetns(netnsPath string, stdin string, args ...string) (string, error) {
	cmd := exec.Command("nsenter", append([]string{"--net=" + netnsPath}, args...)...)
	var stdout, stderr bytes.Buffer
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%s: %s", strings.Join(args, " "), msg)
		}
		return "", fmt.Errorf("%s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

// WaitForInterface waits until an interface exists in a network namespace.
func WaitForInterface(netnsPath string, name string) error {
	deadline := time.Now().Add(waitTimeout)
	for {
		if _, err := RunInNetns(netnsPath, "ip", "link", "show", name); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("interface %s did not appear within %s", name, waitTimeout)
		}
		time.Sleep(waitInterval)
	}
}

// Configure sets up a container interface with a single ip process: it renames the interface from current
// to iface.Name when they differ, sets the MAC address (if any), brings the interface up and then runs the
// extra ip commands (without the leading "ip", e.g. "link set eth1 carrier off").
func Configure(iface Interface, current string, extra ...string) error {
	var batch []string
	if current != iface.Name {
		batch = append(batch, "link set "+current+" name "+iface.Name)
	}
	if iface.MAC != "" {
		batch = append(batch, "link set "+iface.Name+" address "+iface.MAC)
	}
	batch = append(batch, "link set "+iface.Name+" up")
	batch = append(batch, extra...)
	// ip -batch stops at the first failing line and reports it on stderr.
	if _, err := RunInNetnsStdin(iface.NetnsPath, strings.Join(batch, "\n")+"\n", "ip", "-batch", "-"); err != nil {
		return fmt.Errorf("cannot configure %s: %w", iface.Name, err)
	}
	return nil
}

// ApplySysctls applies the already resolved sysctls of an interface with a single sysctl process. The error
// lists every key, because sysctl does not say which one it could not write.
func ApplySysctls(netnsPath string, sysctls map[string]string) error {
	if len(sysctls) == 0 {
		return nil
	}
	assignments := make([]string, 0, len(sysctls))
	for key, value := range sysctls {
		assignments = append(assignments, key+"="+value)
	}
	sort.Strings(assignments)
	if _, err := RunInNetns(netnsPath, append([]string{"sysctl", "-w"}, assignments...)...); err != nil {
		return fmt.Errorf("cannot apply sysctls %s: %w", strings.Join(assignments, " "), err)
	}
	return nil
}

// FinalMAC returns the MAC address of an interface once configured. A static MAC is already known, so no
// process is needed; otherwise it is read through netlink (ip -j): /sys/class/net would show the namespace
// sysfs was mounted in, not the one nsenter entered.
func FinalMAC(iface Interface) (string, error) {
	if iface.MAC != "" {
		return strings.ToLower(iface.MAC), nil
	}
	out, err := RunInNetns(iface.NetnsPath, "ip", "-j", "link", "show", "dev", iface.Name)
	if err != nil {
		return "", fmt.Errorf("cannot read MAC address of %s: %w", iface.Name, err)
	}
	var links []struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal([]byte(out), &links); err != nil || len(links) == 0 {
		return "", fmt.Errorf("cannot parse MAC address of %s from %q", iface.Name, out)
	}
	return links[0].Address, nil
}

// WaitForOperState waits until the operational state of an interface is the given one (e.g. "UP"). Giving
// up is not an error for the caller to fail on: the state is only informative, so the function returns nil
// after the timeout and an error only when the interface cannot be queried.
func WaitForOperState(netnsPath string, name string, state string) error {
	deadline := time.Now().Add(operStateTimeout)
	for {
		out, err := RunInNetns(netnsPath, "ip", "-j", "link", "show", "dev", name)
		if err != nil {
			return fmt.Errorf("cannot read state of %s: %w", name, err)
		}
		var links []struct {
			OperState string `json:"operstate"`
		}
		if json.Unmarshal([]byte(out), &links) == nil && len(links) > 0 && links[0].OperState == state {
			return nil
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(operStateInterval)
	}
}
