# Conduit

[![Test](https://github.com/nicola-strappazzon/conduit/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/nicola-strappazzon/conduit/actions/workflows/test.yml)
[![Latest Release](https://img.shields.io/github/release/nicola-strappazzon/conduit)](https://github.com/nicola-strappazzon/conduit/releases)

[Requirements](#requirements) · [Installation](#installation) · [Usage](#usage)

Conduit is a CLI for AWS SSM and Azure Bastion port forwarding. It opens the SSO login page when needed and reconnects when a session ends.

![Demo](assets/demo.gif)

## Advantages

- Reach private services with one command.
- No public SSH port or SSH keys.
- Handle AWS SSO in your browser.
- Start and stop the bastion `socat` listener for you.
- Reconnect automatically.

## How it works

Conduit sends traffic through an SSM-managed bastion to a private service:

![How Conduit connects: your machine reaches localhost, the traffic travels over an encrypted AWS Systems Manager session to the bastion, and socat forwards it to the private RDS database](assets/how-it-works.svg)

The bastion needs SSM, access to the RDS instance, `socat`, and `sudo`.

Conduit starts or reuses `socat` before it opens the tunnel. On the bastion, `socat` listens on a port between 20000 and 29999 derived from `--host` and `--remote-port`, so tunnels to different services through the same bastion never share a listener, even when they use the same `--remote-port`.

Several Conduit runs, from one or more people, can share a listener. Each run registers itself in `/tmp/conduit-socat-<port>/` on the bastion. When Conduit exits normally, or after `Ctrl+C`, it removes its own entry and stops the `socat` listener only when no other run still uses it. A run that is killed without cleanup leaves its entry behind, so that listener keeps running until the bastion reboots or someone removes the directory and stops it.

It runs this command on the bastion:

```bash
if getent hosts example.cxvub4jf47su.eu-central-1.rds.amazonaws.com >/dev/null; then sudo mkdir -p /tmp/conduit-socat-27227 && sudo touch /tmp/conduit-socat-27227/<run-id>; sudo nohup socat TCP-LISTEN:27227,fork,reuseaddr TCP:example.cxvub4jf47su.eu-central-1.rds.amazonaws.com:3306 </dev/null >/tmp/socat-27227.log 2>&1 & else echo conduit-unr""esolved-host; fi
```

If the bastion cannot resolve `--host`, Conduit exits with an error instead of opening a tunnel that never connects.

## Requirements

### AWS (default provider)

- An AWS profile allowed to start SSM sessions.
- The [Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html) in your `PATH`.
- An SSM-managed bastion that can reach the service.
- `socat` and `sudo` on the bastion.
- Go, using the version in `go.mod`, when building from source.

## Installation

### macOS

Install with Homebrew:

```bash
brew install nicola-strappazzon/tap/conduit
xattr -d com.apple.quarantine /opt/homebrew/bin/conduit
```

Run the second command only if macOS blocks the app.

### From source

Build from source:

```bash
task build
```

Move `conduit` to a directory in your `PATH` to run it from anywhere.

## Usage

Run without flags to see all options:

```bash
conduit
```

Conduit starts `socat` and then opens the tunnel:

```bash
conduit \
  --profile my-profile \
  --target i-bastion \
  --remote-port 3306 \
  --local-port 3306 \
  --host database.internal
```

Use `--reconnect=false` to stop when the session ends.

### Headless servers

The SSO login uses the device authorization flow, so the server does not need a browser. When there is no display (no `DISPLAY` or `WAYLAND_DISPLAY` on Linux, or an SSH session), or when you pass `--no-browser`, Conduit only prints the login URL and code. Open the URL on any device, such as your laptop or phone, and approve the login. The tunnel starts once you approve it.

Press `Ctrl+C` to close the local tunnel. AWS keeps the session record until its timeout.

### Access from your local network

By default, the tunnel is accessible only from the machine running Conduit.
To connect from another device, add `--listen-address` with the server's LAN IP:

```bash
conduit \
  --profile my-profile \
  --target i-bastion \
  --remote-port 3306 \
  --local-port 3307 \
  --host database.internal \
  --listen-address 192.168.1.100 \
  --no-browser
```

Connect to `192.168.1.100:3307` from your other device. Conduit forwards that
listener to the SSM plugin's loopback port and closes active connections when
the session ends. The listener is reopened when Conduit reconnects.

Use `0.0.0.0` to listen on all IPv4 interfaces, or `::` for IPv6. The address
must belong to the machine running Conduit. Devices that can reach this port
can access the forwarded service; its own authentication still applies.

### Sharing an SSO session between instances

When running several Conduit instances with the same SSO session on the same
machine and user account, leave one instance in the default mode to handle
SSO login and renewal. Add `--no-sso-refresh` to the other instances:

```bash
conduit ... --no-sso-refresh
```

These instances read the shared cached tokens and can obtain temporary AWS
role credentials, but never refresh the SSO token or start a device login.
If the shared token expires before the managing instance renews it, credential
requests fail until it is renewed. This flag does not add a background refresh
schedule to the managing instance; it checks SSO when opening or reconnecting
its tunnel.

### Azure Bastion

Select `--provider azure` to forward a private service through an Azure VM or
VM scale set instance using Bastion and Microsoft Entra ID authentication.
AWS remains the default provider.

Azure support is built into the Go binary. Azure CLI, its extensions, OpenSSH
executables, and remote `socat` are not required.

The Bastion must support native client connections (Standard or Premium with
native client support enabled). Your account needs the appropriate Bastion/VM
read permissions and VM login role. The target VM needs Entra SSH login enabled,
SSH TCP forwarding permitted, and network access to the destination service.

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

For a scale set instance, use a target resource ID ending in
`/providers/Microsoft.Compute/virtualMachineScaleSets/<scale-set>/virtualMachines/<instance-id>`.
Use the subscription containing the Bastion and target VM. The target ID must
refer to a current instance; an old developer console ID may no longer exist.

Conduit uses Microsoft's MSAL Go library for device authorization, token
renewal, and key-bound Entra SSH certificates. The first login prints a code
and a URL you can open from another device. Unless `--no-browser` is set,
Conduit also opens the verification page when a browser is available.

Tokens are stored in protected files under the user's configuration directory
(`conduit/azure`, directory mode 0700 and cache file mode 0600). Cached sessions
are reused on subsequent runs. `--tenant-id` selects a specific Entra tenant
(useful for guest accounts); `--client-id` selects a registered public client
application if your organization requires one. The default is Microsoft's
public developer sign-in client. Tenant policies may require an approved app
or restrict device authorization.

Conduit queries Bastion through the official Azure Resource Manager Go SDK,
opens its HTTPS/WebSocket data plane, and runs SSH in Go. The private SSH key
is ephemeral and stays in memory. Bastion Standard and Premium in Azure's
public cloud are supported; the Bastion transport follows Microsoft's CLI
extension protocol because the management SDK does not expose the data plane.

The target VM's SSH host key is recorded on first use in `conduit/azure/known_hosts`
and pinned by VM resource ID. A different key on subsequent runs is rejected;
the error shows the stored and received SHA256 fingerprints. If you have verified
that the VM was legitimately recreated or its SSH keys rotated, rerun the same
command with `--accept-host-key-change`. Conduit replaces only the conflicting
key entries for the current `--target` and continues connecting. This flag applies
only to Azure and authorizes changes for that invocation, including reconnects;
omit it on subsequent runs to restore the default rejection of changed keys.

Forwarding uses native SSH direct-tcpip channels from the VM to the destination,
without opening a remote listener or running setup commands. Add
`--listen-address 192.168.1.100` to connect from your LAN, or
`--reconnect=false` to disable reconnection. Stopping Conduit closes its
listener, active connections, SSH transport, and Bastion session.

`--no-sso-refresh`, `--profile`, `--region`, and `--document` apply only to AWS;
Azure manages its own token renewal.

Native Azure support has offline tests covering MSAL login and refresh-based
certificate issuance, persistent cache, WebSocket transport, SSH forwarding,
host-key pinning, and cancellation. A real connection still needs verification
against your Bastion, Entra policies, and VM SSH forwarding configuration.
