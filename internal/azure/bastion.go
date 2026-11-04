package azure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"conduit/internal/config"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v8"
	"github.com/gorilla/websocket"
)

type bastionTunnel struct {
	ws                *websocket.Conn
	reader            io.Reader
	http              *http.Client
	endpoint          string
	authToken, nodeID string
	closeOnce         sync.Once
	closeErr          error
}

func bastionEndpoint(ctx context.Context, cfg config.Config, cred azcore.TokenCredential) (string, error) {
	client, err := armnetwork.NewBastionHostsClient(cfg.AzureSubscription, cred, nil)
	if err != nil {
		return "", err
	}
	result, err := client.Get(ctx, cfg.AzureResourceGroup, cfg.AzureBastion, nil)
	if err != nil {
		return "", fmt.Errorf("reading Azure Bastion: %w", err)
	}
	if result.SKU == nil || result.SKU.Name == nil || (*result.SKU.Name != "Standard" && *result.SKU.Name != "Premium") {
		return "", fmt.Errorf("Azure Bastion requires Standard or Premium SKU")
	}
	if result.Properties == nil || result.Properties.EnableTunneling == nil || !*result.Properties.EnableTunneling {
		return "", fmt.Errorf("Azure Bastion native client tunneling is not enabled")
	}
	if result.Properties.DNSName == nil {
		return "", fmt.Errorf("Azure Bastion has no DNS endpoint")
	}
	endpoint := *result.Properties.DNSName
	if strings.ContainsAny(endpoint, "/:?#@") || !strings.HasSuffix(endpoint, ".bastion.azure.com") {
		return "", fmt.Errorf("unsupported Azure Bastion DNS endpoint")
	}
	return "https://" + endpoint, nil
}

// openBastionTunnel implements the data-plane protocol used by Microsoft's
// Bastion extension (api/tokens + binary WebSocket webtunnelv2).
func openBastionTunnel(ctx context.Context, endpoint, target, token string, client *http.Client, dialer *websocket.Dialer) (*bastionTunnel, error) {
	form := url.Values{"resourceId": {target}, "protocol": {"tcptunnel"}, "workloadHostPort": {"22"}, "aztoken": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/api/tokens", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opening Bastion session: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, bastionResponseError("Bastion session request", resp, token)
	}
	var result struct {
		AuthToken      string `json:"authToken"`
		NodeID         string `json:"nodeId"`
		WebsocketToken string `json:"websocketToken"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding Bastion session: %w", err)
	}
	if result.AuthToken == "" || result.NodeID == "" || result.WebsocketToken == "" {
		return nil, fmt.Errorf("Bastion returned incomplete session credentials")
	}
	tunnel := &bastionTunnel{endpoint: endpoint, http: client, authToken: result.AuthToken, nodeID: result.NodeID}
	wsURL := strings.Replace(endpoint, "https://", "wss://", 1) + "/webtunnelv2/" + url.PathEscape(result.WebsocketToken) + "?" + url.Values{"X-Node-Id": {result.NodeID}}.Encode()
	ws, response, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		var failure error
		if response != nil {
			failure = bastionResponseError("Bastion WebSocket", response, token, result.AuthToken, result.WebsocketToken)
			if response.Body != nil {
				response.Body.Close()
			}
		}
		tunnel.Close()
		if failure != nil {
			return nil, failure
		}
		// Dial errors can contain the websocket token in the URL; don't log it.
		return nil, fmt.Errorf("opening Bastion WebSocket failed")
	}
	ws.SetReadLimit(4 << 20)
	tunnel.ws = ws
	return tunnel, nil
}

func (t *bastionTunnel) Read(p []byte) (int, error) {
	for {
		if t.reader == nil {
			kind, r, err := t.ws.NextReader()
			if err != nil {
				return 0, err
			}
			if kind != websocket.BinaryMessage && kind != websocket.TextMessage {
				continue
			}
			t.reader = r
		}
		n, err := t.reader.Read(p)
		if err == io.EOF {
			t.reader = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}
func (t *bastionTunnel) Write(p []byte) (int, error) {
	if err := t.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
func (t *bastionTunnel) Close() error {
	t.closeOnce.Do(func() {
		if t.ws != nil {
			t.closeErr = t.ws.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.endpoint+"/api/tokens/"+url.PathEscape(t.authToken), nil)
		if err != nil {
			return
		}
		req.Header.Set("X-Node-Id", t.nodeID)
		resp, err := t.http.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	})
	return t.closeErr
}
func (t *bastionTunnel) LocalAddr() net.Addr  { return t.ws.LocalAddr() }
func (t *bastionTunnel) RemoteAddr() net.Addr { return t.ws.RemoteAddr() }
func (t *bastionTunnel) SetDeadline(deadline time.Time) error {
	if err := t.ws.SetReadDeadline(deadline); err != nil {
		return err
	}
	return t.ws.SetWriteDeadline(deadline)
}
func (t *bastionTunnel) SetReadDeadline(deadline time.Time) error {
	return t.ws.SetReadDeadline(deadline)
}
func (t *bastionTunnel) SetWriteDeadline(deadline time.Time) error {
	return t.ws.SetWriteDeadline(deadline)
}

func managementToken(ctx context.Context, cred azcore.TokenCredential) (string, error) {
	token, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{bastionScope}})
	return token.Token, err
}

// Keep status and a service error code without logging the response body,
// which may contain session credentials. Request IDs allow server-side tracing.
type bastionHTTPError struct {
	stage           string
	status          int
	code, requestID string
	message         string
}

func (e *bastionHTTPError) Error() string {
	message := fmt.Sprintf("%s failed (HTTP %d)", e.stage, e.status)
	if e.code != "" {
		message += "; code=" + e.code
	}
	if e.requestID != "" {
		message += "; request-id=" + e.requestID
	}
	if e.message != "" {
		message += "; message=" + e.message
	}
	if e.status == 403 {
		message += "; verify the current target VM/VMSS instance and Reader access to the VM, its NIC, and Bastion"
	}
	return message
}

var safeServiceCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,127}$`)
var safeRequestID = regexp.MustCompile(`^[A-Za-z0-9-]{1,128}$`)

func bastionResponseError(stage string, response *http.Response, secrets ...string) error {
	result := &bastionHTTPError{stage: stage, status: response.StatusCode}
	if response.Body != nil {
		var data struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Error   json.RawMessage `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 16384)).Decode(&data) == nil {
			code := data.Code
			message := data.Message
			if code == "" {
				var nested struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}
				if json.Unmarshal(data.Error, &nested) == nil {
					code = nested.Code
					if message == "" {
						message = nested.Message
					}
				} else {
					_ = json.Unmarshal(data.Error, &code)
				}
			}
			if safeServiceCode.MatchString(code) {
				result.code = code
			}
			result.message = sanitizeServiceMessage(message, secrets...)
		}
	}
	for _, header := range []string{"x-ms-request-id", "x-ms-correlation-request-id", "request-id"} {
		if id := response.Header.Get(header); safeRequestID.MatchString(id) {
			result.requestID = id
			break
		}
	}
	return result
}

var jwtInMessage = regexp.MustCompile(`[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+`)
var credentialInMessage = regexp.MustCompile(`(?i)(bearer\s+|(?:aztoken|authToken|access_token|refresh_token|websocketToken|token)["'\s:=]+)[A-Za-z0-9_./+%=-]+`)

func sanitizeServiceMessage(message string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	message = jwtInMessage.ReplaceAllString(message, "[redacted JWT]")
	message = credentialInMessage.ReplaceAllString(message, "[redacted credential]")
	message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, message)
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > 512 {
		message = message[:512] + "..."
	}
	return message
}

// Confirm the historical VM/VMSS instance still exists and is readable before
// asking Bastion's data plane to create a session. No changes are performed.
func verifyTarget(ctx context.Context, target string, client *arm.Client) error {
	endpoint, err := url.Parse(client.Endpoint())
	if err != nil {
		return err
	}
	endpoint.Path = target
	endpoint.RawQuery = "api-version=2024-03-01"
	req, err := runtime.NewRequest(ctx, http.MethodGet, endpoint.String())
	if err != nil {
		return err
	}
	response, err := client.Pipeline().Do(req)
	if err != nil {
		return fmt.Errorf("reading Azure target VM: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return bastionResponseError("reading Azure target VM", response)
	}
	return nil
}

func debugToken(token string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return
	}
	var claims struct {
		Audience string `json:"aud"`
		Tenant   string `json:"tid"`
	}
	if json.Unmarshal(data, &claims) == nil {
		log.Printf("Azure token metadata: audience=%q tenant=%q", claims.Audience, claims.Tenant)
	}
}
