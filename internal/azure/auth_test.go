package azure

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	msalerrors "github.com/AzureAD/microsoft-authentication-library-for-go/apps/errors"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/AzureAD/microsoft-authentication-library-for-go/apps/public"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

type identityHTTP func(*http.Request) (*http.Response, error)

func (f identityHTTP) CloseIdleConnections() {}

func (f identityHTTP) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestMSALDeviceLoginCertificateAndPersistentCache(t *testing.T) {
	ca, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	caSigner, err := ssh.NewSignerFromKey(ca)
	require.NoError(t, err)
	deviceCalls, certificateCalls := 0, 0
	client := identityHTTP(func(r *http.Request) (*http.Response, error) {
		data := map[string]any{}
		switch {
		case strings.Contains(r.URL.Path, "openid-configuration"):
			data = map[string]any{"token_endpoint": "https://login.microsoftonline.com/tenant/oauth2/v2.0/token", "authorization_endpoint": "https://login.microsoftonline.com/tenant/oauth2/v2.0/authorize", "device_authorization_endpoint": "https://login.microsoftonline.com/tenant/oauth2/v2.0/devicecode", "issuer": "https://login.microsoftonline.com/tenant/v2.0"}
		case strings.HasSuffix(r.URL.Path, "devicecode"):
			deviceCalls++
			data = map[string]any{"device_code": "device", "user_code": "CODE", "verification_uri": "https://microsoft.com/devicelogin", "expires_in": 600, "interval": 1, "message": "Approve the test code"}
		case strings.HasSuffix(r.URL.Path, "token"):
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			accessToken, kind := "management-token", "Bearer"
			if r.Form.Get("token_type") == "ssh-cert" {
				certificateCalls++
				if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh" {
					return nil, fmt.Errorf("certificate must use cached refresh token")
				}
				var jwk struct{ N, E, Kid string }
				if err := json.Unmarshal([]byte(r.Form.Get("req_cnf")), &jwk); err != nil {
					return nil, err
				}
				if jwk.Kid != r.Form.Get("key_id") {
					return nil, fmt.Errorf("key ID mismatch")
				}
				n, err := base64.RawURLEncoding.DecodeString(jwk.N)
				if err != nil {
					return nil, err
				}
				e, err := base64.RawURLEncoding.DecodeString(jwk.E)
				if err != nil {
					return nil, err
				}
				pub, err := ssh.NewPublicKey(&rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())})
				if err != nil {
					return nil, err
				}
				cert := &ssh.Certificate{Key: pub, CertType: ssh.UserCert, ValidPrincipals: []string{"user@example.com"}, ValidBefore: uint64(time.Now().Add(time.Hour).Unix())}
				if err := cert.SignCert(rand.Reader, caSigner); err != nil {
					return nil, err
				}
				accessToken, kind = base64.StdEncoding.EncodeToString(cert.Marshal()), "ssh-cert"
			}
			payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"aud":"client","iss":"https://login.microsoftonline.com/tenant/v2.0","tid":"tenant","oid":"user","sub":"user","preferred_username":"user@example.com","exp":%d}`, time.Now().Add(time.Hour).Unix())))
			data = map[string]any{"access_token": accessToken, "token_type": kind, "expires_in": 3600, "refresh_token": "refresh", "scope": r.Form.Get("scope"), "client_info": base64.RawURLEncoding.EncodeToString([]byte(`{"uid":"user","utid":"tenant"}`)), "id_token": "header." + payload + ".signature"}
		default:
			return nil, fmt.Errorf("unexpected auth request: %s", r.URL.Path)
		}
		body, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
	})
	path := filepath.Join(t.TempDir(), "cache.json")
	newTestIdentity := func() *identity {
		msal, err := public.New("client", public.WithAuthority("https://login.microsoftonline.com/tenant"), public.WithInstanceDiscovery(false), public.WithHTTPClient(client), public.WithCache(fileCache{path: path}))
		require.NoError(t, err)
		return &identity{client: msal, cfg: config.Config{NoBrowser: true, AzureTenant: "tenant"}}
	}
	i := newTestIdentity()
	token, err := i.GetToken(context.Background(), policy.TokenRequestOptions{Scopes: []string{armScope}})
	require.NoError(t, err)
	require.Equal(t, "management-token", token.Token)
	signer, user, err := i.sshSigner(context.Background())
	require.NoError(t, err)
	require.Equal(t, "user@example.com", user)
	require.IsType(t, &ssh.Certificate{}, signer.PublicKey())
	require.Equal(t, 1, certificateCalls)
	require.Equal(t, 1, deviceCalls)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	// A new process can reuse the protected MSAL cache without device login.
	i = newTestIdentity()
	token, err = i.GetToken(context.Background(), policy.TokenRequestOptions{Scopes: []string{armScope}})
	require.NoError(t, err)
	require.Equal(t, "management-token", token.Token)
	require.Equal(t, 1, deviceCalls)
}

func TestAuthenticationRecoveryClassification(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			err := msalerrors.CallErr{Resp: &http.Response{StatusCode: status}, Err: errors.New("failed")}
			require.Equal(t, status == 400 || status == 401, canAuthorizeAgain(err))
		})
	}
	require.False(t, canAuthorizeAgain(context.Canceled))
	require.False(t, canAuthorizeAgain(context.DeadlineExceeded))
	require.True(t, canAuthorizeAgain(errors.New("no token found")))
}
