// Package azure implements native Entra-authenticated SSH forwarding through
// Azure Bastion without Azure CLI, OpenSSH executables, or remote setup tools.
package azure

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"conduit/internal/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func Run(ctx context.Context, cfg config.Config) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "conduit", "azure")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	identity, err := newIdentity(cfg, dir)
	if err != nil {
		return fmt.Errorf("configuring Azure identity: %w", err)
	}
	return run(ctx, cfg, func(ctx context.Context) error { return runSession(ctx, cfg, identity, dir) })
}

func run(ctx context.Context, cfg config.Config, session func(context.Context) error) error {
	for ctx.Err() == nil {
		err := session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if !cfg.Reconnect || permanentSessionError(err) {
			return err
		}
		if err != nil {
			log.Printf("Azure tunnel ended: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(cfg.ReconnectMS) * time.Millisecond):
		}
	}
	return nil
}

func runSession(ctx context.Context, cfg config.Config, identity *identity, dir string) error {
	address := cfg.ListenAddress
	if address == "" {
		address = "127.0.0.1"
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(address, cfg.LocalPort))
	if err != nil {
		return fmt.Errorf("opening Azure local listener: %w", err)
	}
	defer listener.Close()
	token, err := managementToken(ctx, identity)
	if err != nil {
		return fmt.Errorf("Azure authentication: %w", err)
	}
	endpoint, err := bastionEndpoint(ctx, cfg, identity)
	if err != nil {
		return err
	}
	armClient, err := arm.NewClient("conduit", "v0.0.0", identity, nil)
	if err != nil {
		return err
	}
	if err = verifyTarget(ctx, cfg.Target, armClient); err != nil {
		var response *bastionHTTPError
		if errors.As(err, &response) && response.status == 404 {
			return fmt.Errorf("%w%s", err, missingTargetDetails(ctx, cfg.Target, armClient))
		}
		return err
	}
	if cfg.Debug {
		log.Printf("Azure target exists and is readable: %s", cfg.Target)
		debugToken(token)
	}
	signer, user, err := identity.sshSigner(ctx)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	tunnel, err := openBastionTunnel(ctx, endpoint, cfg.Target, token, client, websocket.DefaultDialer)
	if err != nil {
		return err
	}
	defer tunnel.Close()
	// Close the transport on cancellation even while SSH is handshaking.
	stop := context.AfterFunc(ctx, func() { tunnel.Close() })
	defer stop()
	callback, err := hostKeyCallback(filepath.Join(dir, "known_hosts"), cfg.Target, cfg.AcceptHostKeyChange)
	if err != nil {
		return err
	}
	handshakeTimeout := time.AfterFunc(30*time.Second, func() { tunnel.Close() })
	connection, channels, requests, err := ssh.NewClientConn(tunnel, endpoint, &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: callback})
	handshakeTimeout.Stop()
	if err != nil {
		return fmt.Errorf("Azure VM SSH authentication: %w", err)
	}
	sshClient := ssh.NewClient(connection, channels, requests)
	defer sshClient.Close()
	log.Printf("Azure tunnel ready on %s -> %s", listener.Addr(), net.JoinHostPort(cfg.Host, cfg.RemotePort))
	return serveSSH(ctx, listener, sshClient, net.JoinHostPort(cfg.Host, cfg.RemotePort))
}

func hostKeyCallback(path, target string, acceptChange bool) (ssh.HostKeyCallback, error) {
	// Pin keys by resource ID, not the transient WebSocket address or SSH port.
	sum := sha256.Sum256([]byte(target))
	host := hex.EncodeToString(sum[:]) + ".conduit.azure:22"
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	check, err := knownhosts.New(path)
	if err != nil {
		return nil, err
	}
	return func(_ string, remote net.Addr, key ssh.PublicKey) error {
		err := check(host, remote, key)
		if err == nil {
			return nil
		}
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			return fmt.Errorf("checking Azure VM host key in %s: %w", path, err)
		}
		if len(keyErr.Want) > 0 {
			if !acceptChange {
				var fingerprints []string
				for _, want := range keyErr.Want {
					fingerprints = append(fingerprints, ssh.FingerprintSHA256(want.Key))
				}
				return fmt.Errorf("Azure VM host key does not match %s for target %s. The VM may have been recreated or its SSH keys rotated.\nStored key(s): %s\nReceived key: %s\nIf you have verified the change, rerun with --accept-host-key-change: %w", path, target, strings.Join(fingerprints, ", "), ssh.FingerprintSHA256(key), err)
			}
			if err := replaceHostKey(path, host, key, keyErr.Want); err != nil {
				return fmt.Errorf("replacing Azure VM host key: %w", err)
			}
			log.Printf("replaced Azure VM host key for %s: %s", target, ssh.FingerprintSHA256(key))
			check, err = knownhosts.New(path)
			return err
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = fmt.Fprintln(file, knownhosts.Line([]string{host}, key))
		if err == nil {
			log.Printf("recorded Azure VM host key %s", ssh.FingerprintSHA256(key))
			check, err = knownhosts.New(path)
		}
		return err
	}, nil
}

// replaceHostKey preserves unrelated entries and replaces the file atomically.
func replaceHostKey(path, host string, key ssh.PublicKey, old []knownhosts.KnownKey) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.SplitAfter(string(data), "\n")
	for _, entry := range old {
		if entry.Line < 1 || entry.Line > len(lines) {
			return fmt.Errorf("%s changed while replacing the host key; retry", path)
		}
		line := lines[entry.Line-1]
		fields := strings.Fields(line)
		// Conduit writes one alias per line. Refuse to remove entries that
		// have been manually shared with other hosts or marked as authorities.
		if len(fields) < 3 || fields[0] != knownhosts.Normalize(host) || fields[1] != entry.Key.Type() || fields[2] != strings.Fields(string(ssh.MarshalAuthorizedKey(entry.Key)))[1] {
			return fmt.Errorf("entry at %s:%d is not dedicated to this target; update it manually", path, entry.Line)
		}
		lines[entry.Line-1] = ""
	}
	contents := strings.Join(lines, "")
	if contents != "" && !strings.HasSuffix(contents, "\n") {
		contents += "\n"
	}
	contents += knownhosts.Line([]string{host}, key) + "\n"
	file, err := os.CreateTemp(filepath.Dir(path), ".known_hosts-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(contents); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func serveSSH(parent context.Context, listener net.Listener, client *ssh.Client, target string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { listener.Close(); client.Close() })
	defer stop()
	finished := make(chan error, 1)
	go func() { finished <- client.Wait(); cancel() }()
	go keepAlive(ctx, client, cancel)
	var connections sync.WaitGroup
	defer connections.Wait()
	for {
		conn, err := listener.Accept()
		if err != nil {
			cancel()
			if parent.Err() != nil {
				return nil
			}
			select {
			case waitErr := <-finished:
				return fmt.Errorf("Azure SSH session closed: %v", waitErr)
			default:
				return err
			}
		}
		connections.Add(1)
		go func() {
			defer connections.Done()
			defer conn.Close()
			closeClient := context.AfterFunc(ctx, func() { conn.Close() })
			defer closeClient()
			dialCtx, stopDial := context.WithTimeout(ctx, 10*time.Second)
			remote, err := client.DialContext(dialCtx, "tcp", target)
			stopDial()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("Azure SSH forwarding to %s failed: %v", target, err)
				}
				return
			}
			defer remote.Close()
			closeRemote := context.AfterFunc(ctx, func() { remote.Close() })
			defer closeRemote()
			log.Print("Connection accepted")
			copyConnection(conn, remote)
		}()
	}
}

func copyConnection(a, b net.Conn) {
	var copies sync.WaitGroup
	copyStream := func(dst, src net.Conn) {
		defer copies.Done()
		_, _ = io.Copy(dst, src)
		if half, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	copies.Add(2)
	go copyStream(a, b)
	go copyStream(b, a)
	copies.Wait()
}

func keepAlive(ctx context.Context, client *ssh.Client, cancel context.CancelFunc) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		done := make(chan struct{})
		go func() { _, _, _ = client.SendRequest("keepalive@openssh.com", true, nil); close(done) }()
		timer := time.NewTimer(10 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-done:
			timer.Stop()
		case <-timer.C:
			cancel()
			return
		}
	}
}

func permanentSessionError(err error) bool {
	var keyError *knownhosts.KeyError
	var revokedError *knownhosts.RevokedError
	if errors.As(err, &keyError) || errors.As(err, &revokedError) {
		return true
	}
	status := 0
	var bastionError *bastionHTTPError
	var armError *azcore.ResponseError
	if errors.As(err, &bastionError) {
		status = bastionError.status
	} else if errors.As(err, &armError) {
		status = armError.StatusCode
	}
	return status == 400 || status == 401 || status == 403 || status == 404
}
