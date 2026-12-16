// Package socat builds the commands that manage a bastion listener.
package socat

import (
	"context"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
)

// Bastion listener ports are derived from host and port so that tunnels to
// different services through the same bastion never share a listener. The
// range sits below the Linux ephemeral range and above well-known services.
const (
	listenPortBase  = 20000
	listenPortRange = 10000
)

// unresolvedMarker is printed by the setup command when the bastion cannot
// resolve the host. The command writes it split by an empty string so that the
// terminal echo of the command itself never matches.
const unresolvedMarker = "conduit-unresolved-host"

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// Runner runs a command in an interactive session on an SSM-managed target.
type Runner interface {
	Run(context.Context, string, string) (string, error)
}

// Manager ensures a bastion listener is ready before port forwarding begins.
type Manager struct {
	runner Runner
}

// NewManager returns a Manager that uses runner to execute commands remotely.
func NewManager(runner Runner) Manager {
	return Manager{runner: runner}
}

// Ensure asks the bastion to start or reuse the listener for port.
func (m Manager) Ensure(ctx context.Context, target, host, port string) error {
	command, err := EnsureCommand(host, port)
	if err != nil {
		return err
	}

	output, err := m.runner.Run(ctx, target, command)
	if err != nil {
		return fmt.Errorf("running socat setup: %w", err)
	}
	if strings.Contains(output, unresolvedMarker) {
		return fmt.Errorf("host %s does not resolve from bastion %s", host, target)
	}
	return nil
}

// Stop stops the listener for host and port without affecting socat listeners
// for other services.
func (m Manager) Stop(ctx context.Context, target, host, port string) error {
	command, err := StopCommand(host, port)
	if err != nil {
		return err
	}

	_, err = m.runner.Run(ctx, target, command)
	if err != nil {
		return fmt.Errorf("stopping socat: %w", err)
	}
	return nil
}

// ListenPort returns the bastion port that forwards to host:port.
func ListenPort(host, port string) (string, error) {
	listen, _, err := listenPort(host, port)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(listen), nil
}

func listenPort(host, port string) (int, int, error) {
	value, err := strconv.Atoi(port)
	if err != nil || value < 1 || value > 65535 {
		return 0, 0, fmt.Errorf("port must be an integer between 1 and 65535")
	}
	if !hostnamePattern.MatchString(host) {
		return 0, 0, fmt.Errorf("host must be a hostname or IP address")
	}
	sum := fnv.New32a()
	_, _ = fmt.Fprintf(sum, "%s:%d", host, value)
	return listenPortBase + int(sum.Sum32()%listenPortRange), value, nil
}

// EnsureCommand builds the socat command used on the bastion. It starts the
// listener only when the bastion can resolve host; socat resolves the target
// on each connection, so a wrong host would otherwise fail silently.
func EnsureCommand(host, port string) (string, error) {
	listen, value, err := listenPort(host, port)
	if err != nil {
		return "", err
	}

	half := len(unresolvedMarker) / 2
	return fmt.Sprintf("if getent hosts %s >/dev/null; then sudo nohup socat TCP-LISTEN:%d,fork,reuseaddr TCP:%s:%d </dev/null >/tmp/socat-%d.log 2>&1 & else echo %s\"\"%s; fi",
		host, listen, host, value, listen, unresolvedMarker[:half], unresolvedMarker[half:]), nil
}

// StopCommand builds the command that stops the listener for host and port.
func StopCommand(host, port string) (string, error) {
	listen, value, err := listenPort(host, port)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("sudo pkill -f 'socat TCP-LISTEN:%d,fork,reuseaddr TCP:%s:%d' || true", listen, host, value), nil
}
