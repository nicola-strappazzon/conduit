package azure

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"conduit/internal/browser"
	"conduit/internal/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/AzureAD/microsoft-authentication-library-for-go/apps/cache"
	msalerrors "github.com/AzureAD/microsoft-authentication-library-for-go/apps/errors"
	"github.com/AzureAD/microsoft-authentication-library-for-go/apps/public"
	"golang.org/x/crypto/ssh"
)

const armScope = "https://management.azure.com/.default"

// Bastion uses the management audience requested by the official extension.
const bastionScope = "https://management.core.windows.net/.default"
const sshScope = "ce6ff14a-7fdc-4685-bbe0-f6afdfcfa8e0/.default"

// The public developer client used by Azure's developer sign-in libraries.
const developerClientID = "04b07795-8ddb-461a-bbee-02f9e1bf7b46"

type identity struct {
	client  public.Client
	account public.Account
	cfg     config.Config
	mu      sync.Mutex
}

func newIdentity(cfg config.Config, dir string) (*identity, error) {
	tenant := cfg.AzureTenant
	if tenant == "" {
		tenant = "organizations"
	}
	clientID := cfg.AzureClientID
	if clientID == "" {
		clientID = developerClientID
	}
	sum := sha256.Sum256([]byte(tenant + ":" + clientID))
	client, err := public.New(clientID, public.WithAuthority("https://login.microsoftonline.com/"+tenant), public.WithCache(fileCache{path: filepath.Join(dir, hex.EncodeToString(sum[:])+".json")}))
	if err != nil {
		return nil, err
	}
	return &identity{client: client, cfg: cfg}, nil
}

func (i *identity) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.account.HomeAccountID == "" {
		accounts, err := i.client.Accounts(ctx)
		if err != nil {
			return azcore.AccessToken{}, err
		}
		if len(accounts) > 0 {
			i.account = accounts[0]
		}
	}
	options := []public.AcquireSilentOption{public.WithSilentAccount(i.account)}
	if i.account.Realm != "" {
		options = append(options, public.WithTenantID(i.account.Realm))
	}
	result, err := i.client.AcquireTokenSilent(ctx, opts.Scopes, options...)
	if err != nil {
		if ctx.Err() != nil {
			return azcore.AccessToken{}, ctx.Err()
		}
		if !canAuthorizeAgain(err) {
			return azcore.AccessToken{}, fmt.Errorf("renewing Azure credentials: %w", err)
		}
		// MSAL manages the refresh token. Cache misses or rejected grants need
		// device authorization; never log token responses.
		code, loginErr := i.client.AcquireTokenByDeviceCode(ctx, opts.Scopes)
		if loginErr != nil {
			return azcore.AccessToken{}, fmt.Errorf("starting Azure device login: %w", loginErr)
		}
		log.Print(code.Result.Message)
		if !i.cfg.NoBrowser && browser.Available() {
			if openErr := browser.Open(code.Result.VerificationURL, i.cfg.ChromeProfile); openErr != nil {
				log.Printf("open the Azure login URL manually: %v", openErr)
			}
		}
		result, err = code.AuthenticationResult(ctx)
		if err != nil {
			return azcore.AccessToken{}, fmt.Errorf("Azure authorization: %w", err)
		}
	}
	i.account = result.Account
	return azcore.AccessToken{Token: result.AccessToken, ExpiresOn: result.ExpiresOn}, nil
}

// sshCertificateScheme supplies the same key-bound token request parameters
// as Microsoft's SSH extension. MSAL handles the underlying refresh grant.
type sshCertificateScheme struct{ jwk, keyID string }

func (s sshCertificateScheme) TokenRequestParams() map[string]string {
	return map[string]string{"token_type": "ssh-cert", "req_cnf": s.jwk, "key_id": s.keyID}
}
func (s sshCertificateScheme) KeyID() string                                  { return s.keyID }
func (s sshCertificateScheme) AccessTokenType() string                        { return "ssh-cert" }
func (s sshCertificateScheme) FormatAccessToken(token string) (string, error) { return token, nil }

func certificateScheme(key *rsa.PublicKey) (sshCertificateScheme, error) {
	n := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())
	hash := sha256.Sum256([]byte(n + e))
	kid := hex.EncodeToString(hash[:])
	data, err := json.Marshal(map[string]string{"kty": "RSA", "n": n, "e": e, "kid": kid})
	return sshCertificateScheme{jwk: string(data), keyID: kid}, err
}

func (i *identity) sshSigner(ctx context.Context) (ssh.Signer, string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, "", err
	}
	scheme, err := certificateScheme(&key.PublicKey)
	if err != nil {
		return nil, "", err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	options := []public.AcquireSilentOption{public.WithSilentAccount(i.account), public.WithAuthenticationScheme(scheme)}
	if i.account.Realm != "" {
		options = append(options, public.WithTenantID(i.account.Realm))
	}
	result, err := i.client.AcquireTokenSilent(ctx, []string{sshScope}, options...)
	if err != nil {
		return nil, "", fmt.Errorf("requesting Entra SSH certificate: %w", err)
	}
	return certificateSigner(result.AccessToken, key)
}

func certificateSigner(token string, key *rsa.PrivateKey) (ssh.Signer, string, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return nil, "", fmt.Errorf("decoding Entra SSH certificate: %w", err)
	}
	publicKey, err := ssh.ParsePublicKey(data)
	if err != nil {
		return nil, "", fmt.Errorf("parsing Entra SSH certificate: %w", err)
	}
	cert, ok := publicKey.(*ssh.Certificate)
	if !ok || cert.CertType != ssh.UserCert || len(cert.ValidPrincipals) == 0 {
		return nil, "", fmt.Errorf("Entra returned an invalid SSH user certificate")
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, "", err
	}
	certSigner, err := ssh.NewCertSigner(cert, signer)
	return certSigner, strings.ToLower(cert.ValidPrincipals[0]), err
}

type fileCache struct{ path string }

func (f fileCache) Replace(ctx context.Context, c cache.Unmarshaler, _ cache.ReplaceHints) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := os.ReadFile(f.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.Unmarshal(data)
}
func (f fileCache) Export(ctx context.Context, c cache.Marshaler, _ cache.ExportHints) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := c.Marshal()
	if err != nil {
		return err
	}
	return writePrivateFile(f.path, data)
}
func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".conduit-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// A transport failure or service outage isn't fixed by another login.
func canAuthorizeAgain(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return false
	}
	var callErr msalerrors.CallErr
	if errors.As(err, &callErr) {
		if callErr.Resp == nil {
			return false
		}
		return callErr.Resp.StatusCode == http.StatusBadRequest || callErr.Resp.StatusCode == http.StatusUnauthorized
	}
	return true // MSAL cache misses (including no account/token found).
}
