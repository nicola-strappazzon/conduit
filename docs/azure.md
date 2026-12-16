# Azure guide

[Back to README](../README.md)

Select `--provider azure` to forward a private service through an Azure VM or VM scale set instance, using Bastion and Microsoft Entra ID. AWS remains the default provider.

Azure support is built into the binary: the Azure CLI, its extensions, OpenSSH and a remote `socat` are not required.

## Requirements

- A Bastion that supports native client connections: Standard or Premium, with native client support enabled.
- Bastion and VM read permissions and a VM login role for your account.
- On the target VM: Entra SSH login enabled, SSH TCP forwarding allowed, and network access to the destination service.

## Usage

```bash
conduit \
  --provider azure \
  --subscription '<subscription-id>' \
  --resource-group '<bastion-resource-group>' \
  --bastion '<bastion-name>' \
  --target '/subscriptions/<subscription-id>/resourceGroups/<vm-resource-group>/providers/Microsoft.Compute/virtualMachines/<vm-name>' \
  --host '<database>.mysql.database.azure.com' \
  --remote-port 3306 \
  --local-port 3307 \
  --no-browser
```

Use the subscription that contains the Bastion and the target VM. The target must be a current instance; an old developer console ID may no longer exist.

For a scale set instance, use a target ID ending in `/providers/Microsoft.Compute/virtualMachineScaleSets/<scale-set>/virtualMachines/<instance-id>`.

`--listen-address`, `--reconnect=false` and `--debug` work as with AWS. `--no-sso-refresh`, `--profile`, `--region` and `--document` apply only to AWS.

## Login and tokens

The first login prints a code and a URL you can open from any device. Unless `--no-browser` is set, Conduit also opens the page when a browser is available.

Tokens are cached under your configuration directory in `conduit/azure` (directory mode 0700, files 0600) and reused on later runs.

- `--tenant-id` selects a specific Entra tenant, useful for guest accounts.
- `--client-id` selects a registered public client application, if your organization requires one. The default is Microsoft's public developer sign-in client. Tenant policies may require an approved app or restrict device login.

## Host key changes

The VM's SSH host key is recorded on first use in `conduit/azure/known_hosts`, pinned to the VM resource ID. If the key changes later, Conduit refuses to connect and shows the stored and received SHA256 fingerprints.

If you have verified that the VM was legitimately recreated or its keys rotated, rerun the same command with `--accept-host-key-change`. Conduit replaces only the entries for that `--target`. The flag applies to that run, reconnects included; leave it out afterwards so changed keys are rejected again.

## How it works

Conduit finds the Bastion through the Azure Resource Manager Go SDK, opens its HTTPS/WebSocket data plane, and runs SSH in Go with an ephemeral key that stays in memory and an Entra SSH certificate obtained with MSAL. The service is reached through SSH `direct-tcpip` channels from the VM, so nothing is started on the VM. Stopping Conduit closes its listener, active connections, the SSH transport and the Bastion session.

The Bastion transport follows the protocol of Microsoft's CLI extension, because the management SDK does not expose the data plane. Bastion Standard and Premium in Azure's public cloud are supported.

## Status

Offline tests cover the login and certificate refresh, the token cache, the WebSocket transport, SSH forwarding, host key pinning and cancellation. A real connection still needs to be verified against your Bastion, Entra policies and the VM's SSH forwarding configuration.
