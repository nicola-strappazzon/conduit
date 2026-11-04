package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

// Missing scale set instances commonly result from replacing console VMs.
// List current resource IDs for the user; never silently change the target.
func missingTargetDetails(ctx context.Context, target string, client *arm.Client) string {
	marker := "/virtualMachineScaleSets/"
	at := strings.Index(strings.ToLower(target), strings.ToLower(marker))
	if at < 0 {
		return ""
	}
	remainder := target[at+len(marker):]
	name, _, ok := strings.Cut(remainder, "/")
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	setsPath := target[:at] + "/virtualMachineScaleSets"
	requestedSet := setsPath + "/" + name
	ids, err := listResourceIDs(ctx, requestedSet+"/virtualMachines", client)
	if err == nil && len(ids) > 0 {
		return targetSuggestions(ids)
	}
	if err != nil {
		var response *bastionHTTPError
		if !errors.As(err, &response) || response.status != 404 {
			return "; could not list current instances: " + err.Error()
		}
	}
	sets, err := listResourceIDs(ctx, setsPath, client)
	if err != nil {
		return "; could not list current scale sets: " + err.Error()
	}
	if len(sets) == 0 {
		return "; no scale sets were returned in the target resource group"
	}
	var candidates []string
	for index, set := range sets {
		if index >= 10 {
			break
		}
		// Only follow resource IDs in the originally requested resource group.
		if !strings.HasPrefix(strings.ToLower(set), strings.ToLower(setsPath)+"/") {
			continue
		}
		current, listErr := listResourceIDs(ctx, set+"/virtualMachines", client)
		if listErr == nil {
			candidates = append(candidates, current...)
		}
		if len(candidates) >= 20 {
			break
		}
	}
	if len(candidates) > 0 {
		return targetSuggestions(candidates)
	}
	return "; no current VMSS instances could be listed; check the current console resource ID in Azure Portal"
}

func targetSuggestions(ids []string) string {
	text := "; current VMSS instances (choose the intended console and use its ID as --target):"
	for index, id := range ids {
		if index >= 20 {
			text += "\n(list limited to 20 instances)"
			break
		}
		text += "\n  " + id
	}
	return text
}

func listResourceIDs(ctx context.Context, path string, client *arm.Client) ([]string, error) {
	endpoint, err := url.Parse(client.Endpoint())
	if err != nil {
		return nil, err
	}
	endpoint.Path = path
	endpoint.RawQuery = "api-version=2024-03-01"
	request, err := runtime.NewRequest(ctx, http.MethodGet, endpoint.String())
	if err != nil {
		return nil, err
	}
	response, err := client.Pipeline().Do(request)
	if err != nil {
		return nil, fmt.Errorf("listing Azure targets: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, bastionResponseError("listing Azure targets", response)
	}
	var result struct {
		Value []struct {
			ID string `json:"id"`
		} `json:"value"`
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding Azure targets: %w", err)
	}
	var ids []string
	for _, item := range result.Value {
		if strings.HasPrefix(strings.ToLower(item.ID), strings.ToLower(path)+"/") {
			ids = append(ids, item.ID)
		}
	}
	return ids, nil
}
