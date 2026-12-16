package socat

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
)

type fakeRunner struct {
	target  string
	command string
	output  string
	err     error
}

func (r *fakeRunner) Run(_ context.Context, target, command string) (string, error) {
	r.target = target
	r.command = command
	return r.output, r.err
}

func TestEnsureCommand(t *testing.T) {
	listen, err := ListenPort("database.internal", "3306")
	assert.NoError(t, err)

	command, err := EnsureCommand("database.internal", "3306", "owner-1")

	assert.NoError(t, err)
	assert.Equal(t, "if getent hosts database.internal >/dev/null; then sudo mkdir -p /tmp/conduit-socat-"+listen+" && sudo touch /tmp/conduit-socat-"+listen+"/owner-1; sudo nohup socat TCP-LISTEN:"+listen+",fork,reuseaddr TCP:database.internal:3306 </dev/null >/tmp/socat-"+listen+".log 2>&1 & else echo conduit-unr\"\"esolved-host; fi", command)
	assert.NotContains(t, command, unresolvedMarker)
}

func TestListenPortIsStableAndInRange(t *testing.T) {
	first, err := ListenPort("database.internal", "3306")
	assert.NoError(t, err)
	second, err := ListenPort("database.internal", "3306")
	assert.NoError(t, err)

	assert.Equal(t, first, second)
	value, err := strconv.Atoi(first)
	assert.NoError(t, err)
	assert.GreaterOrEqual(t, value, listenPortBase)
	assert.Less(t, value, listenPortBase+listenPortRange)
}

func TestListenPortDiffersPerHost(t *testing.T) {
	replica2, err := ListenPort("factorialmysql8-read-replica-2.c6msda1noilq.eu-central-1.rds.amazonaws.com", "3306")
	assert.NoError(t, err)
	replica4, err := ListenPort("factorialmysql8-read-replica-4.c6msda1noilq.eu-central-1.rds.amazonaws.com", "3306")
	assert.NoError(t, err)

	assert.NotEqual(t, replica2, replica4)
}

func TestEnsureCommandRejectsInvalidPort(t *testing.T) {
	_, err := EnsureCommand("database.internal", "invalid", "owner-1")

	assert.EqualError(t, err, "port must be an integer between 1 and 65535")
}

func TestEnsureCommandRejectsInvalidHost(t *testing.T) {
	_, err := EnsureCommand("database.internal; rm", "3306", "owner-1")

	assert.EqualError(t, err, "host must be a hostname or IP address")
}

func TestStopCommand(t *testing.T) {
	listen, err := ListenPort("database.internal", "3306")
	assert.NoError(t, err)

	command, err := StopCommand("database.internal", "3306", "owner-1")

	assert.NoError(t, err)
	assert.Equal(t, "sudo rm -f /tmp/conduit-socat-"+listen+"/owner-1; if sudo rmdir /tmp/conduit-socat-"+listen+" 2>/dev/null; then sudo pkill -f 'socat TCP-LISTEN:"+listen+",fork,reuseaddr TCP:database.internal:3306'; fi; true", command)
}

func TestManagerEnsure(t *testing.T) {
	runner := &fakeRunner{}

	err := NewManager(runner).Ensure(context.Background(), "i-bastion", "database.internal", "3306", "owner-1")

	assert.NoError(t, err)
	assert.Equal(t, "i-bastion", runner.target)
	assert.Contains(t, runner.command, "TCP:database.internal:3306")
}

func TestManagerEnsureReturnsRunnerError(t *testing.T) {
	runner := &fakeRunner{err: errors.New("sudo failed")}

	err := NewManager(runner).Ensure(context.Background(), "i-bastion", "database.internal", "3306", "owner-1")

	assert.EqualError(t, err, "running socat setup: sudo failed")
}

func TestManagerEnsureFailsWhenHostDoesNotResolve(t *testing.T) {
	command, err := EnsureCommand("database.internal", "3306", "owner-1")
	assert.NoError(t, err)
	// The pty transcript holds the echoed command followed by its output.
	runner := &fakeRunner{output: command + "\r\n" + unresolvedMarker + "\r\nexit\r\n"}

	err = NewManager(runner).Ensure(context.Background(), "i-bastion", "database.internal", "3306", "owner-1")

	assert.EqualError(t, err, "host database.internal does not resolve from bastion i-bastion")
}

func TestManagerEnsureIgnoresEchoedCommand(t *testing.T) {
	command, err := EnsureCommand("database.internal", "3306", "owner-1")
	assert.NoError(t, err)
	runner := &fakeRunner{output: command + "\r\nexit\r\n"}

	err = NewManager(runner).Ensure(context.Background(), "i-bastion", "database.internal", "3306", "owner-1")

	assert.NoError(t, err)
}

func TestCommandsRejectInvalidOwner(t *testing.T) {
	_, err := EnsureCommand("database.internal", "3306", "../x")
	assert.EqualError(t, err, "owner must contain only letters, digits and dashes")

	_, err = StopCommand("database.internal", "3306", "")
	assert.EqualError(t, err, "owner must contain only letters, digits and dashes")
}

func TestManagerStop(t *testing.T) {
	runner := &fakeRunner{}

	err := NewManager(runner).Stop(context.Background(), "i-bastion", "database.internal", "3306", "owner-1")

	assert.NoError(t, err)
	assert.Equal(t, "i-bastion", runner.target)
	assert.Contains(t, runner.command, "/owner-1;")
}
