# Conduit

[![Test](https://github.com/nicola-strappazzon/conduit/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/nicola-strappazzon/conduit/actions/workflows/test.yml)
[![Latest Release](https://img.shields.io/github/release/nicola-strappazzon/conduit)](https://github.com/nicola-strappazzon/conduit/releases)

[Installation](#installation) · [Usage](#usage) · [AWS guide](docs/aws.md) · [Azure guide](docs/azure.md)

Reach private databases and services from your laptop with one command. Conduit opens an AWS SSM or Azure Bastion tunnel, handles the login for you, and reconnects when the session drops.

![Demo](assets/demo.gif)

## Why Conduit

- **One command.** No AWS CLI incantations, no SSH config.
- **Nothing exposed.** No public SSH port and no SSH keys to manage.
- **Login handled.** AWS SSO or Microsoft Entra ID in your browser, or a URL and code on headless servers.
- **Bastion set up for you.** Starts and stops the `socat` listener on the AWS bastion, shared safely between users.
- **Stays connected.** Reconnects automatically when a session ends.
- **Clear errors.** Tells you when the local port is busy or the host does not resolve, instead of hanging.

## How it works

![How Conduit connects: your machine reaches localhost, the traffic travels over an encrypted AWS Systems Manager session to the bastion, and socat forwards it to the private RDS database](assets/how-it-works.svg)

Details on the bastion listener are in the [AWS guide](docs/aws.md#the-bastion-listener).

## Installation

### macOS

Using [Homebrew](https://brew.sh/):

```bash
brew install nicola-strappazzon/tap/conduit
```

The Homebrew cask automatically removes the macOS quarantine attribute from the
installed binary. No manual `xattr` command is needed. This applies only on macOS.

### Linux

From the release archive:

```bash
curl -sL https://github.com/nicola-strappazzon/conduit/releases/latest/download/conduit_linux_amd64.tar.gz | tar -xz conduit
sudo mv conduit /usr/local/bin/conduit
```

For ARM, replace `amd64` with `arm64`.

### From source

With Go (the version in `go.mod`):

```bash
task build
```

Then move `conduit` to a directory in your `PATH`.

## Usage

### AWS

You need an AWS profile allowed to start SSM sessions, the [Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html), and an SSM-managed bastion with `socat` and `sudo` that can reach the service.

```bash
conduit \
  --profile my-profile \
  --target i-bastion \
  --host database.internal \
  --remote-port 3306 \
  --local-port 3306
```

Then connect to `127.0.0.1:3306`. Press `Ctrl+C` to close the tunnel.

### Azure

Conduit does not need the Azure CLI, OpenSSH or `socat`. See the [Azure guide](docs/azure.md) for the Bastion and VM requirements.

```bash
conduit \
  --provider azure \
  --subscription '<subscription-id>' \
  --resource-group '<bastion-resource-group>' \
  --bastion '<bastion-name>' \
  --target '/subscriptions/<subscription-id>/resourceGroups/<vm-resource-group>/providers/Microsoft.Compute/virtualMachines/<vm-name>' \
  --host '<database>.mysql.database.azure.com' \
  --remote-port 3306 \
  --local-port 3307
```

### Common options

| Flag | What it does |
| --- | --- |
| `--no-browser` | Print the login URL and code instead of opening a browser. |
| `--listen-address 192.168.1.100` | Accept connections from your local network, not only this machine. |
| `--reconnect=false` | Stop when the session ends. |
| `--no-sso-refresh` | AWS only: reuse the SSO session of another Conduit instead of renewing it. |
| `--debug` | Show session details. |

Run `conduit` without flags to see every option. The [AWS guide](docs/aws.md) and [Azure guide](docs/azure.md) cover headless servers, LAN access, shared SSO sessions and troubleshooting.

## Release validation

The [Release Check workflow](.github/workflows/release-check.yml) validates the
GoReleaser configuration, builds a snapshot, and installs its generated cask in a
temporary Homebrew prefix on macOS. It checks that quarantine is removed and the
CLI starts successfully, without publishing a release or changing existing
Homebrew installations.
