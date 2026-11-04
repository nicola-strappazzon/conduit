package azure

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/require"
)

type preflightCredential struct{}

func (preflightCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestTargetPreflight(t *testing.T) {
	for _, status := range []int{200, 403, 404} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			target := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets/console/virtualMachines/9"
			transport := identityHTTP(func(r *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodGet, r.Method)
				require.Equal(t, target, r.URL.Path)
				require.Equal(t, "2024-03-01", r.URL.Query().Get("api-version"))
				require.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				body := `{"error":{"code":"ResourceNotFound","message":"The VMSS instance does not exist"}}`
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			client, err := arm.NewClient("conduit", "v0.0.0", preflightCredential{}, &arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}})
			require.NoError(t, err)
			err = verifyTarget(context.Background(), target, client)
			if status == 200 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "reading Azure target VM")
				require.ErrorContains(t, err, "ResourceNotFound")
				require.True(t, permanentSessionError(err))
			}
		})
	}
}

func TestMissingTargetListsCurrentInstances(t *testing.T) {
	prefix := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Compute/virtualMachineScaleSets"
	paths := []string{}
	transport := identityHTTP(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		status, body := 200, `{}`
		switch r.URL.Path {
		case prefix + "/old/virtualMachines":
			status = 404
			body = `{"error":{"code":"NotFound"}}`
		case prefix:
			body = `{"value":[{"id":"` + prefix + `/current"}]}`
		case prefix + "/current/virtualMachines":
			body = `{"value":[{"id":"` + prefix + `/current/virtualMachines/2"}]}`
		default:
			t.Errorf("unexpected discovery request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	client, err := arm.NewClient("conduit", "v0.0.0", preflightCredential{}, &arm.ClientOptions{ClientOptions: policy.ClientOptions{Transport: transport}})
	require.NoError(t, err)
	result := missingTargetDetails(context.Background(), prefix+"/old/virtualMachines/9", client)
	require.Contains(t, result, prefix+"/current/virtualMachines/2")
	require.Contains(t, result, "choose")
	require.Len(t, paths, 3)
}
