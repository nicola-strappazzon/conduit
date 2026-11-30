// Package config defines Conduit's command-line configuration.
package config

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// Config holds the values accepted by the Conduit command line.
type Config struct {
	Provider            string
	AzureTenant         string
	AzureClientID       string
	AzureSubscription   string
	AzureResourceGroup  string
	AzureBastion        string
	Profile             string
	Region              string
	Target              string
	Document            string
	ListenAddress       string
	LocalPort           string
	RemotePort          string
	Reconnect           bool
	ReconnectMS         int
	ChromeProfile       string
	NoBrowser           bool
	NoSSORefresh        bool
	Debug               bool
	AcceptHostKeyChange bool
	Host                string
}

// Defaults returns the configuration used before command-line flags are read.
func Defaults() Config {
	return Config{
		Provider:      "aws",
		Profile:       "name",
		ListenAddress: "127.0.0.1",
		Region:        "eu-central-1",
		Document:      "AWS-StartPortForwardingSession",
		Reconnect:     true,
		ReconnectMS:   2000,
	}
}

// Validate checks the values that must be supplied for a port-forwarding session.
func (c Config) Validate() error {
	if c.Provider != "" && c.Provider != "aws" && c.Provider != "azure" {
		return fmt.Errorf("--provider must be aws or azure")
	}
	if c.AcceptHostKeyChange && c.Provider != "azure" {
		return fmt.Errorf("--accept-host-key-change is only supported with Azure")
	}
	if c.Provider == "azure" && c.NoSSORefresh {
		return fmt.Errorf("--no-sso-refresh is only supported with AWS; Azure manages its own token cache")
	}
	if missing := c.missingRequiredFlags(); len(missing) > 0 {
		return fmt.Errorf("required flag(s) %s not set", strings.Join(missing, ", "))
	}
	if c.Provider == "azure" && c.AzureTenant != "" && !regexp.MustCompile(`^[A-Za-z0-9.-]+$`).MatchString(c.AzureTenant) {
		return fmt.Errorf("--tenant-id must be a tenant ID or domain")
	}
	if c.Provider == "azure" && !azureTargetPattern.MatchString(c.Target) {
		return fmt.Errorf("--target must be an Azure VM or VM scale set instance resource ID")
	}
	if err := validatePort("local-port", c.LocalPort); err != nil {
		return err
	}
	if err := validatePort("remote-port", c.RemotePort); err != nil {
		return err
	}
	if c.ListenAddress != "" && net.ParseIP(c.ListenAddress) == nil {
		return fmt.Errorf("--listen-address must be an IP address")
	}
	if !hostnamePattern.MatchString(c.Host) {
		return fmt.Errorf("--host must be a hostname or IP address")
	}
	return nil
}

func (c Config) missingRequiredFlags() []string {
	var missing []string
	if c.Target == "" {
		missing = append(missing, `"target"`)
	}
	if c.LocalPort == "" {
		missing = append(missing, `"local-port"`)
	}
	if c.RemotePort == "" {
		missing = append(missing, `"remote-port"`)
	}
	if c.Host == "" {
		missing = append(missing, `"host"`)
	}
	if c.Provider == "azure" {
		if c.AzureSubscription == "" {
			missing = append(missing, `"subscription"`)
		}
		if c.AzureResourceGroup == "" {
			missing = append(missing, `"resource-group"`)
		}
		if c.AzureBastion == "" {
			missing = append(missing, `"bastion"`)
		}
	}
	return missing
}

func validatePort(name, value string) error {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("--%s must be an integer between 1 and 65535", name)
	}
	return nil
}

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]*[A-Za-z0-9])?$`)

var azureTargetPattern = regexp.MustCompile(`(?i)^/subscriptions/[^/[:space:]]+/resourceGroups/[^/[:space:]]+/providers/Microsoft\.Compute/(virtualMachines/[^/[:space:]]+|virtualMachineScaleSets/[^/[:space:]]+/virtualMachines/[^/[:space:]]+)$`)
