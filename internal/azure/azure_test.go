package azure

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/config"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestBastionTunnelRoundTrip(t *testing.T) {
	var deleted atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if _, exists := r.Form["token"]; exists {
				t.Error("initial Bastion session must omit the token field")
			}
			if r.Form.Get("resourceId") != "vm-id" || r.Form.Get("aztoken") != "access-token" || r.Form.Get("workloadHostPort") != "22" || r.Form.Get("protocol") != "tcptunnel" {
				t.Error("unexpected session parameters")
			}
			io.WriteString(w, `{"authToken":"auth","nodeId":"node","websocketToken":"ws"}`)
		case r.Method == http.MethodDelete:
			if r.URL.Path != "/api/tokens/auth" || r.Header.Get("X-Node-Id") != "node" {
				t.Error("unexpected cleanup")
			}
			deleted.Add(1)
			w.WriteHeader(204)
		default:
			if r.URL.Path != "/webtunnelv2/ws" || r.URL.Query().Get("X-Node-Id") != "node" {
				t.Error("unexpected websocket URL")
			}
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.Close()
			kind, data, err := ws.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if kind != websocket.BinaryMessage {
				t.Error("expected binary frame")
			}
			_ = ws.WriteMessage(websocket.BinaryMessage, data[:2])
			_ = ws.WriteMessage(websocket.BinaryMessage, data[2:])
		}
	}))
	defer server.Close()
	dialer := &websocket.Dialer{TLSClientConfig: server.Client().Transport.(*http.Transport).TLSClientConfig}
	tunnel, err := openBastionTunnel(context.Background(), server.URL, "vm-id", "access-token", server.Client(), dialer)
	require.NoError(t, err)
	defer tunnel.Close()
	_, err = tunnel.Write([]byte("hello"))
	require.NoError(t, err)
	result := make([]byte, 5)
	_, err = io.ReadFull(tunnel, result)
	require.NoError(t, err)
	require.Equal(t, "hello", string(result))
	require.NoError(t, tunnel.Close())
	require.NoError(t, tunnel.Close())
	require.EqualValues(t, 1, deleted.Load())
}

func TestBastionFailureDoesNotLeakResponse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403); io.WriteString(w, "secret-token") }))
	defer server.Close()
	_, err := openBastionTunnel(context.Background(), server.URL, "vm", "secret", server.Client(), websocket.DefaultDialer)
	require.ErrorContains(t, err, "403")
	require.NotContains(t, err.Error(), "secret")
}

func TestCertificateSigner(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	cert := &ssh.Certificate{Key: signer.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"User@Example.com"}, ValidBefore: ssh.CertTimeInfinity}
	require.NoError(t, cert.SignCert(rand.Reader, signer))
	result, user, err := certificateSigner(base64.StdEncoding.EncodeToString(cert.Marshal()), key)
	require.NoError(t, err)
	require.Equal(t, "user@example.com", user)
	require.Equal(t, cert.Marshal(), result.PublicKey().Marshal())
	wrongKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	_, _, err = certificateSigner(base64.StdEncoding.EncodeToString(cert.Marshal()), wrongKey)
	require.Error(t, err)
	scheme, err := certificateScheme(&key.PublicKey)
	require.NoError(t, err)
	require.Equal(t, "ssh-cert", scheme.TokenRequestParams()["token_type"])
	require.JSONEq(t, scheme.jwk, scheme.TokenRequestParams()["req_cnf"])
}

func TestHostKeyPinning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	callback, err := hostKeyCallback(path, "vm-resource-id", false)
	require.NoError(t, err)
	addr := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22}
	require.NoError(t, callback("ignored", addr, signer.PublicKey()))
	callback, err = hostKeyCallback(path, "vm-resource-id", false)
	require.NoError(t, err)
	require.NoError(t, callback("ignored", addr, signer.PublicKey()))
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	otherSigner, err := ssh.NewSignerFromKey(other)
	require.NoError(t, err)
	// A mismatch must be actionable, permanent, and leave the file intact.
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	mismatch := callback("ignored", addr, otherSigner.PublicKey())
	require.ErrorContains(t, mismatch, "does not match")
	require.ErrorContains(t, mismatch, "--accept-host-key-change")
	require.ErrorContains(t, mismatch, ssh.FingerprintSHA256(signer.PublicKey()))
	require.ErrorContains(t, mismatch, ssh.FingerprintSHA256(otherSigner.PublicKey()))
	require.True(t, permanentSessionError(mismatch))
	cfg := config.Defaults()
	calls := 0
	require.ErrorIs(t, run(context.Background(), cfg, func(context.Context) error {
		calls++
		if calls > 1 {
			t.Fatal("host key mismatch must stop reconnection")
		}
		return errors.Join(errors.New("SSH handshake failed"), mismatch)
	}), mismatch)
	require.Equal(t, 1, calls)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)

	// Keep a second target and a comment to verify replacement is scoped.
	unrelated, err := hostKeyCallback(path, "another-vm", false)
	require.NoError(t, err)
	require.NoError(t, unrelated("ignored", addr, signer.PublicKey()))
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString("# keep this comment\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	before, err = os.ReadFile(path)
	require.NoError(t, err)

	callback, err = hostKeyCallback(path, "vm-resource-id", true)
	require.NoError(t, err)
	require.NoError(t, callback("ignored", addr, otherSigner.PublicKey()))
	// A repeated check should not append duplicate keys.
	require.NoError(t, callback("ignored", addr, otherSigner.PublicKey()))
	after, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.SplitAfter(string(before), "\n")[1:3], strings.SplitAfter(string(after), "\n")[:2])
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())

	callback, err = hostKeyCallback(path, "vm-resource-id", false)
	require.NoError(t, err)
	require.NoError(t, callback("ignored", addr, otherSigner.PublicKey()))
	require.Error(t, callback("ignored", addr, signer.PublicKey()))
	unrelated, err = hostKeyCallback(path, "another-vm", false)
	require.NoError(t, err)
	require.NoError(t, unrelated("ignored", addr, signer.PublicKey()))
	require.Error(t, unrelated("ignored", addr, otherSigner.PublicKey()))

	// Explicit acceptance must never override a revoked key.
	revokedPath := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(revokedPath, []byte("@revoked "+knownhosts.Line([]string{"*"}, otherSigner.PublicKey())+"\n"), 0600))
	callback, err = hostKeyCallback(revokedPath, "vm-resource-id", true)
	require.NoError(t, err)
	var revoked *knownhosts.RevokedError
	err = callback("ignored", addr, otherSigner.PublicKey())
	require.ErrorAs(t, err, &revoked)
	require.True(t, permanentSessionError(err))
}

func TestReconnectAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.Defaults()
	cfg.ReconnectMS = 0
	calls := 0
	require.NoError(t, run(ctx, cfg, func(context.Context) error {
		calls++
		if calls == 2 {
			cancel()
		}
		return errors.New("disconnected")
	}))
	require.Equal(t, 2, calls)
	cfg.Reconnect = false
	expected := errors.New("failed")
	require.ErrorIs(t, run(context.Background(), cfg, func(context.Context) error { return expected }), expected)
}

// Test native direct-tcpip channels against a local SSH server. No Azure
// account, az executable, ssh binary, or remote socat is involved.
func TestNativeSSHForwardAndCancellation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)
	server, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer server.Close()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		raw, err := server.Accept()
		if err != nil {
			return
		}
		conn, channels, requests, err := ssh.NewServerConn(raw, serverConfig)
		if err != nil {
			raw.Close()
			return
		}
		defer conn.Close()
		go ssh.DiscardRequests(requests)
		for newChannel := range channels {
			if newChannel.ChannelType() != "direct-tcpip" {
				newChannel.Reject(ssh.UnknownChannelType, "unexpected")
				continue
			}
			channel, requests, err := newChannel.Accept()
			if err != nil {
				return
			}
			go ssh.DiscardRequests(requests)
			go func() { defer channel.Close(); _, _ = io.Copy(channel, channel) }()
		}
	}()
	client, err := ssh.Dial("tcp", server.Addr().String(), &ssh.ClientConfig{User: "test", HostKeyCallback: ssh.FixedHostKey(signer.PublicKey())})
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveSSH(ctx, listener, client, "database.internal:3306") }()
	conn, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Write([]byte("mysql-traffic"))
	require.NoError(t, err)
	got := make([]byte, len("mysql-traffic"))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	require.Equal(t, "mysql-traffic", string(got))
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("native forwarding did not stop")
	}
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SSH transport remained open")
	}
}

func TestBastionAuthorizationFailureDoesNotReconnect(t *testing.T) {
	cfg := config.Defaults()
	calls := 0
	expected := &bastionHTTPError{stage: "Bastion session request", status: 403}
	err := run(context.Background(), cfg, func(context.Context) error { calls++; return expected })
	require.ErrorIs(t, err, expected)
	require.Equal(t, 1, calls)
}

func TestSafeBastionErrorDetails(t *testing.T) {
	response := &http.Response{StatusCode: 403, Header: http.Header{"X-Ms-Request-Id": []string{"1234-abcd"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"AuthorizationFailed","message":"secret-token"},"authToken":"secret-token"}`))}
	err := bastionResponseError("Bastion session request", response, "secret-token")
	require.ErrorContains(t, err, "AuthorizationFailed")
	require.ErrorContains(t, err, "1234-abcd")
	require.NotContains(t, err.Error(), "secret-token")
	for _, status := range []int{400, 401, 403, 404, 429, 500} {
		require.Equal(t, status < 429, permanentSessionError(&bastionHTTPError{status: status}))
	}
}

func TestSanitizedServiceMessage(t *testing.T) {
	message := sanitizeServiceMessage("VM not found. access_token=abcdef Bearer abcdefgh secretvalue eyJhbGciOiJIUzI1NiJ9.eyJ0aWQiOiJ0ZW5hbnQifQ.c2lnbmF0dXJl\n", "secretvalue")
	require.Contains(t, message, "VM not found")
	require.NotContains(t, message, "abcdef")
	require.NotContains(t, message, "secretvalue")
	require.NotContains(t, message, "eyJ")
	require.NotContains(t, message, "\n")
}
