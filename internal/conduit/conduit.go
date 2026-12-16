// Package conduit runs the port-forwarding application.
package conduit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"conduit/internal/aws"
	"conduit/internal/azure"
	"conduit/internal/browser"
	"conduit/internal/config"
	"conduit/internal/socat"

	"github.com/creack/pty"
)

type sessionClient interface {
	StartSession(context.Context, aws.SessionParams) (*aws.Session, error)
	PluginArgs(*aws.Session) []string
}

type dependencies struct {
	newClient        func(context.Context, string, string) (sessionClient, error)
	ensureSSOLogin   func(context.Context, string, string, func(string) error) error
	openURL          func(string, string) error
	browserAvailable func() bool
	checkLocalPort   func(string, string) error
	runSession       func(context.Context, sessionClient, aws.SessionParams, config.Config) error
	ensureSocat      func(context.Context, sessionClient, string, string, string, string) error
	stopSocat        func(context.Context, sessionClient, string, string, string, string) error
	wait             func(context.Context, time.Duration) error
}

// Run opens the tunnel and reconnects according to cfg.
func Run(cfg config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if cfg.Provider == "azure" {
		return azure.Run(ctx, cfg)
	}
	return runWithContext(ctx, cfg, productionDependencies(cfg))
}

func productionDependencies(cfg config.Config) dependencies {
	return dependencies{
		newClient: func(ctx context.Context, profile, region string) (sessionClient, error) {
			if cfg.NoSSORefresh {
				return aws.NewClientWithoutSSORefresh(ctx, profile, region)
			}
			return aws.NewClient(ctx, profile, region)
		},
		ensureSSOLogin:   aws.EnsureSSOLogin,
		openURL:          browser.Open,
		browserAvailable: browser.Available,
		checkLocalPort:   checkLocalPort,
		runSession:       runOnce,
		ensureSocat:      ensureSocat,
		stopSocat:        stopSocat,
		wait:             waitForReconnect,
	}
}

func runWithContext(ctx context.Context, cfg config.Config, deps dependencies) error {
	// Fail before touching the bastion: session-manager-plugin does not report
	// a busy local port, so the tunnel would silently never accept traffic.
	if err := deps.checkLocalPort(cfg.ListenAddress, cfg.LocalPort); err != nil {
		return err
	}

	client, err := deps.newClient(ctx, cfg.Profile, cfg.Region)
	if err != nil {
		return err
	}
	// owner identifies this run on the bastion so that exiting never stops a
	// listener another conduit still uses.
	owner, err := newOwnerID()
	if err != nil {
		return err
	}
	var socatReady bool
	defer func() {
		if !socatReady {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = deps.stopSocat(cleanupCtx, client, cfg.Target, cfg.Host, cfg.RemotePort, owner)
	}()

	bastionPort, err := socat.ListenPort(cfg.Host, cfg.RemotePort)
	if err != nil {
		return err
	}
	parameters := map[string][]string{
		"portNumber":      {bastionPort},
		"localPortNumber": {cfg.LocalPort},
	}
	params := aws.SessionParams{
		Target:     cfg.Target,
		Document:   cfg.Document,
		Parameters: parameters,
	}

	var openURL func(string) error
	if !cfg.NoBrowser && deps.browserAvailable() {
		openURL = func(url string) error { return deps.openURL(url, cfg.ChromeProfile) }
	}

	for {
		if ctx.Err() != nil {
			return nil
		}

		if !cfg.NoSSORefresh {
			if err := deps.ensureSSOLogin(ctx, cfg.Profile, cfg.Region, openURL); err != nil {
				return fmt.Errorf("SSO login: %w", err)
			}
		}
		if err := deps.ensureSocat(ctx, client, cfg.Target, cfg.Host, cfg.RemotePort, owner); err != nil {
			return fmt.Errorf("ensuring socat: %w", err)
		}
		socatReady = true

		err := deps.runSession(ctx, client, params, cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Println(err.Error())
		}

		if ctx.Err() != nil {
			return nil
		}
		if !cfg.Reconnect {
			return nil
		}

		if cfg.Debug {
			log.Printf("session ended, reconnecting in %dms...", cfg.ReconnectMS)
		}
		if err := deps.wait(ctx, time.Duration(cfg.ReconnectMS)*time.Millisecond); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
	}
}

// checkLocalPort reports whether the local port can be bound on address.
func checkLocalPort(address, port string) error {
	if address == "" {
		address = "127.0.0.1"
	}
	endpoint := net.JoinHostPort(address, port)
	listener, err := net.Listen("tcp", endpoint)
	if err != nil {
		return fmt.Errorf("local port %s is already in use (is another tunnel running?): %w", endpoint, err)
	}
	return listener.Close()
}

func newOwnerID() (string, error) {
	value := make([]byte, 8)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("generating session id: %w", err)
	}
	return hex.EncodeToString(value), nil
}

func ensureSocat(ctx context.Context, client sessionClient, target, host, port, owner string) error {
	return socat.NewManager(commandRunner{client: client}).Ensure(ctx, target, host, port, owner)
}

func stopSocat(ctx context.Context, client sessionClient, target, host, port, owner string) error {
	return socat.NewManager(commandRunner{client: client}).Stop(ctx, target, host, port, owner)
}

type commandRunner struct {
	client sessionClient
}

func (r commandRunner) Run(ctx context.Context, target, command string) (string, error) {
	session, err := r.client.StartSession(ctx, aws.SessionParams{
		Target:   target,
		Document: aws.InteractiveCommandDocument,
		Parameters: map[string][]string{
			"command": {"bash -l"},
		},
	})
	if err != nil {
		return "", err
	}

	cmd := exec.CommandContext(ctx, aws.PluginBinary, r.client.PluginArgs(session)...)
	terminal, err := pty.Start(cmd)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("%s not found in PATH; install it with: brew install --cask session-manager-plugin", aws.PluginBinary)
		}
		return "", fmt.Errorf("starting interactive socat setup session: %w", err)
	}
	defer terminal.Close()

	var output bytes.Buffer
	outputDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&output, terminal)
		close(outputDone)
	}()

	select {
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		<-outputDone
		return "", ctx.Err()
	case <-time.After(time.Second):
	}

	if _, err := io.WriteString(terminal, shellScript(command)); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		<-outputDone
		return "", fmt.Errorf("sending socat setup command: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		<-outputDone
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("%s not found in PATH; install it with: brew install --cask session-manager-plugin", aws.PluginBinary)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return output.String(), fmt.Errorf("running socat setup session: %w", err)
	}
	<-outputDone

	return output.String(), nil
}

// shellScript wraps command so that bash reads it and the final exit as one
// compound command before running any of it. Foreground sudo flushes pending
// terminal input, so an exit typed on its own line after the command would be
// discarded and the setup session would never end.
func shellScript(command string) string {
	return "{ " + command + "\n}; exit\n"
}

func waitForReconnect(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

func runOnce(ctx context.Context, client sessionClient, params aws.SessionParams, cfg config.Config) error {
	if cfg.ListenAddress != "" && cfg.ListenAddress != "127.0.0.1" {
		forward, err := newLocalForward(ctx, cfg.ListenAddress, cfg.LocalPort)
		if err != nil {
			return err
		}
		defer forward.Close()
		parameters := make(map[string][]string, len(params.Parameters))
		for key, value := range params.Parameters {
			parameters[key] = value
		}
		parameters["localPortNumber"] = []string{forward.targetPort}
		params.Parameters = parameters
		log.Printf("listening on %s", forward.listener.Addr())
	}
	session, err := client.StartSession(ctx, params)
	if err != nil {
		return err
	}

	if cfg.Debug {
		log.Printf("forwarding localhost:%s -> %s:%s", cfg.LocalPort, cfg.Target, cfg.RemotePort)
	}

	cmd := exec.CommandContext(ctx, aws.PluginBinary, client.PluginArgs(session)...)
	cmd.Stdin = os.Stdin
	pluginLog := newLineLogWriter(func(line string) {
		if cfg.Debug {
			log.Print(line)
			return
		}
		if normalLine := normalPluginLogLine(line); normalLine != "" {
			log.Print(normalLine)
		}
	})
	cmd.Stdout = pluginLog
	cmd.Stderr = pluginLog

	err = cmd.Run()
	pluginLog.Flush()
	if ctx.Err() != nil {
		return context.Canceled
	}
	if errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%s not found in PATH; install it with: brew install --cask session-manager-plugin", aws.PluginBinary)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", aws.PluginBinary, err)
	}
	return nil
}

type lineLogWriter struct {
	mu      sync.Mutex
	pending []byte
	logLine func(string)
}

func newLineLogWriter(logLine func(string)) *lineLogWriter {
	return &lineLogWriter{logLine: logLine}
}

func (w *lineLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.pending = append(w.pending, p...)
	w.writeCompleteLines()
	return len(p), nil
}

func (w *lineLogWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.log(strings.TrimSpace(string(w.pending)))
	w.pending = nil
}

func (w *lineLogWriter) writeCompleteLines() {
	for {
		newline := bytes.IndexByte(w.pending, '\n')
		if newline == -1 {
			return
		}
		w.log(strings.TrimSpace(string(w.pending[:newline])))
		w.pending = w.pending[newline+1:]
	}
}

func (w *lineLogWriter) log(line string) {
	if line != "" {
		w.logLine(line)
	}
}

func normalPluginLogLine(line string) string {
	if line == "Waiting for connections..." {
		return line
	}
	if strings.HasPrefix(line, "Connection accepted for session") {
		return "Connection accepted"
	}

	lowercaseLine := strings.ToLower(line)
	if strings.Contains(lowercaseLine, "error") ||
		strings.Contains(lowercaseLine, "failed") ||
		strings.Contains(lowercaseLine, "denied") ||
		strings.Contains(lowercaseLine, "unable") {
		return line
	}

	return ""
}
