// Package cli defines Conduit's Cobra command.
package cli

import (
	"conduit/internal/cli/version"
	"conduit/internal/config"

	"github.com/spf13/cobra"
)

// RunFunc executes Conduit with a validated configuration.
type RunFunc func(config.Config) error

// NewRootCmd creates Conduit's root command.
func NewRootCmd(run RunFunc) *cobra.Command {
	opts := config.Defaults()
	cmd := &cobra.Command{
		Use:           "conduit",
		Short:         "A CLI that simplifies AWS SSM and Azure Bastion port forwarding.",
		Long:          "Conduit opens and maintains AWS SSM or Azure Bastion port-forwarding connections. It handles login and can reconnect automatically when a session ends.",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().NFlag() == 0 {
				return cmd.Help()
			}
			if err := opts.Validate(); err != nil {
				return err
			}
			return run(opts)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&opts.Provider, "provider", opts.Provider, "Cloud provider: aws or azure")
	flags.StringVar(&opts.AzureTenant, "tenant-id", opts.AzureTenant, "Microsoft Entra tenant ID or domain (optional)")
	flags.StringVar(&opts.AzureClientID, "client-id", opts.AzureClientID, "Microsoft Entra public client application ID (optional)")
	flags.StringVar(&opts.AzureSubscription, "subscription", opts.AzureSubscription, "Azure subscription ID (required for Azure)")
	flags.StringVar(&opts.AzureResourceGroup, "resource-group", opts.AzureResourceGroup, "Azure Bastion resource group (required for Azure)")
	flags.StringVar(&opts.AzureBastion, "bastion", opts.AzureBastion, "Azure Bastion name (required for Azure)")
	flags.StringVar(&opts.Profile, "profile", opts.Profile, "AWS profile")
	flags.StringVar(&opts.Region, "region", opts.Region, "AWS region")
	flags.StringVar(&opts.Target, "target", opts.Target, "SSM instance ID or Azure VM/VMSS instance resource ID (required)")
	flags.StringVar(&opts.Document, "document", opts.Document, "SSM document")
	flags.StringVar(&opts.RemotePort, "remote-port", opts.RemotePort, "Remote port (required)")
	flags.StringVar(&opts.ListenAddress, "listen-address", opts.ListenAddress, "Local IP address to listen on")
	flags.StringVar(&opts.LocalPort, "local-port", opts.LocalPort, "Local port (required)")
	flags.BoolVar(&opts.Reconnect, "reconnect", opts.Reconnect, "Reconnect automatically")
	flags.IntVar(&opts.ReconnectMS, "reconnect-delay-ms", opts.ReconnectMS, "Reconnect delay (ms)")
	flags.StringVar(&opts.ChromeProfile, "chrome-profile", opts.ChromeProfile, "Chrome profile for SSO")
	flags.BoolVar(&opts.NoSSORefresh, "no-sso-refresh", opts.NoSSORefresh, "Use cached SSO tokens without refreshing or starting login")
	flags.BoolVar(&opts.NoBrowser, "no-browser", opts.NoBrowser, "Print the SSO login URL instead of opening a browser")
	flags.BoolVar(&opts.AcceptHostKeyChange, "accept-host-key-change", false, "Replace a changed SSH host key for the Azure target after verifying the change")
	flags.BoolVar(&opts.Debug, "debug", opts.Debug, "Show session details")
	flags.StringVar(&opts.Host, "host", opts.Host, "Service host (required)")
	cmd.AddCommand(version.NewCommand())

	return cmd
}
