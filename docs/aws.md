# AWS guide

[Back to README](../README.md)

## Requirements

- An AWS profile allowed to start SSM sessions.
- The [Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html) in your `PATH`.
- An SSM-managed bastion that can reach the service.
- `socat` and `sudo` on the bastion.

## The bastion listener

Conduit starts or reuses `socat` on the bastion before it opens the tunnel. `socat` listens on a port between 20000 and 29999 derived from `--host` and `--remote-port`, so tunnels to different services through the same bastion never share a listener, even when they use the same `--remote-port`.

Before starting `socat`, Conduit checks that the bastion can resolve `--host`. If it cannot, Conduit exits with an error instead of opening a tunnel that never connects.

Several Conduit runs, from one or more people, can share a listener. Each run registers itself in `/tmp/conduit-socat-<port>/` on the bastion. When Conduit exits normally, or after `Ctrl+C`, it removes its own entry and stops `socat` only when no other run still uses it. A run killed without cleanup leaves its entry behind, so that listener keeps running until the bastion reboots or someone removes the directory and stops it.

This is the command Conduit runs on the bastion:

```bash
if getent hosts example.cxvub4jf47su.eu-central-1.rds.amazonaws.com >/dev/null; then sudo mkdir -p /tmp/conduit-socat-27227 && sudo touch /tmp/conduit-socat-27227/<run-id>; sudo nohup socat TCP-LISTEN:27227,fork,reuseaddr TCP:example.cxvub4jf47su.eu-central-1.rds.amazonaws.com:3306 </dev/null >/tmp/socat-27227.log 2>&1 & else echo conduit-unr""esolved-host; fi
```

## Headless servers

The SSO login uses the device authorization flow, so the server does not need a browser. When there is no display (no `DISPLAY` or `WAYLAND_DISPLAY` on Linux, or an SSH session), or when you pass `--no-browser`, Conduit only prints the login URL and code. Open the URL on any device, approve the login, and the tunnel starts.

`Ctrl+C` closes the local tunnel. AWS keeps the session record until its timeout.

## Access from your local network

By default, only the machine running Conduit can use the tunnel. To connect from another device, add `--listen-address` with the server's LAN IP:

```bash
conduit \
  --profile my-profile \
  --target i-bastion \
  --host database.internal \
  --remote-port 3306 \
  --local-port 3307 \
  --listen-address 192.168.1.100 \
  --no-browser
```

Then connect to `192.168.1.100:3307` from the other device. Conduit forwards that listener to the SSM plugin's loopback port, closes active connections when the session ends, and reopens the listener when it reconnects.

Use `0.0.0.0` for all IPv4 interfaces, or `::` for IPv6. The address must belong to the machine running Conduit. Any device that can reach the port can reach the service, whose own authentication still applies.

## Sharing an SSO session between instances

When several Conduit instances use the same SSO session on the same machine and user account, leave one in the default mode to handle login and renewal, and add `--no-sso-refresh` to the others:

```bash
conduit ... --no-sso-refresh
```

Those instances read the cached tokens and get temporary role credentials, but never refresh the SSO token or start a login. If the token expires before the managing instance renews it, they fail until it is renewed. The managing instance checks SSO only when it opens or reconnects its tunnel; there is no background refresh.

## Troubleshooting

- **`local port ... is already in use`**: another tunnel, often an older Conduit, already listens on `--local-port`. Close it or pick another port.
- **`host ... does not resolve from bastion ...`**: `--host` is misspelled or the bastion's DNS cannot see it. Check the endpoint name.
- **The tunnel opens but the client gets no answer**: run with `--debug` and check `/tmp/socat-<port>.log` on the bastion.
