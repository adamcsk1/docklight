# Connect a remote Docker host over SSH

This guide connects an [existing Docklight UI](docker.md#local-ui-and-agent) on Linux to a new agent on Ubuntu 24.04. Only the VPS SSH port needs to be reachable from the UI. Docklight opens connections on demand.

```text
UI host                         VPS
Docklight UI  ── SSH ──>  sshd  ──>  127.0.0.1:8081  ──>  Docklight Agent
```

Replace `vps.example.com` and `2222` throughout with your VPS hostname and **existing** SSH port. The examples use a new account named `docklight-tunnel` and a Compose root of `/srv/compose`. Use Bash for the commands below.

## 1. VPS: deploy the agent

Use Docker Engine 28 or newer and Docker Compose v2 or newer. Older Docker releases can expose loopback publications to other machines on the same network segment. Run these commands as the operator who manages your Compose projects, not the tunnel account.

Use a new directory under your existing Compose root. If you change `/srv/compose`, update `STACKS_ROOT` and **both sides** of the bind mount to the same absolute path. The agent needs the original paths to resolve Compose files and relative mounts.

```bash
mkdir -m 700 /srv/compose/docklight-agent
cd /srv/compose/docklight-agent
mkdir agent-data
(umask 077; openssl rand -hex 32 | sed 's/^/AGENT_TOKEN=/' > .env)
```

Save this as `compose.yml`:

```yaml
services:
  docklight-agent:
    image: ghcr.io/adamcsk1/docklight-agent:latest
    labels:
      io.docklight.role: agent
    environment:
      AGENT_TOKEN: ${AGENT_TOKEN:?required}
      STACKS_ROOT: /srv/compose
      BUILDX_CONFIG: /data/buildx
    ports:
      - "127.0.0.1:8081:8081"
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /srv/compose:/srv/compose:ro
      - ./agent-data:/data
    restart: unless-stopped
```

The Docker socket grants host-level control. Keep the token private and unique to this agent. Do not publish port 8081 through a firewall rule or reverse proxy.

```bash
docker compose up -d
docker compose ps
docker compose port docklight-agent 8081
curl -fsS http://127.0.0.1:8081/healthz
```

Wait for `healthy`. The published address must be `127.0.0.1:8081` and the response should be `ok`. The health check tests Docker access but does not require the token.

## 2. VPS: restrict a new SSH account

Keep your administrator session open until a second administrator login succeeds. Run this section as root. Stop if the account or its home directory already exists.

```bash
useradd -m -U -s /usr/sbin/nologin docklight-tunnel
passwd -l docklight-tunnel
chown root:root /home/docklight-tunnel
chmod 755 /home/docklight-tunnel
install -d -o root -g root -m 755 /home/docklight-tunnel/.ssh
id docklight-tunnel
sshd -T | grep -E '^(usepam|allowusers|denyusers|allowgroups|denygroups|authorizedkeysfile) '
grep '^Include' /etc/ssh/sshd_config
```

This assumes Ubuntu's `UsePAM yes`, `.ssh/authorized_keys` and `Include /etc/ssh/sshd_config.d/*.conf`. Check existing access rules. If you use `AllowUsers`, add `docklight-tunnel` to the existing list, preserving every administrator. Do not grant the account sudo or Docker group membership.

Create `/etc/ssh/sshd_config.d/90-docklight-tunnel.conf` as root:

```text
Match User docklight-tunnel
    AuthenticationMethods publickey
    PubkeyAuthentication yes
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    AllowTcpForwarding local
    AllowStreamLocalForwarding no
    PermitOpen 127.0.0.1:8081
    PermitListen none
    AllowAgentForwarding no
    X11Forwarding no
    PermitTTY no
    PermitTunnel no
    PermitUserRC no
    MaxSessions 0
```

`MaxSessions 0` blocks shells, commands and subsystems such as SFTP while allowing forwarding. Check the effective settings before installing a key. Earlier matching rules can take precedence.

```bash
sshd -t
sshd -T -C user=docklight-tunnel | grep -E '^(authenticationmethods|pubkeyauthentication|allowtcpforwarding|allowstreamlocalforwarding|disableforwarding|permitopen|permitlisten|maxsessions) '
```

Expect the values above and `disableforwarding no`. If validation succeeds, reload SSH and test a second administrator login.

```bash
sshd -t && systemctl reload ssh
ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub
```

Keep the **host fingerprint** from this trusted session for step 4.

## 3. UI host: generate a dedicated key

From the UI Compose directory, use a new `ui-ssh` directory outside version control. Docklight requires an unencrypted private key. Restrict access to the operating-system user running the UI.

```bash
mkdir -m 700 ui-ssh
ssh-keygen -t ed25519 -N '' -C docklight-vps -f ui-ssh/vps_key
ssh-keygen -lf ui-ssh/vps_key.pub
cat ui-ssh/vps_key.pub
```

Copy only the public line beginning with `ssh-ed25519`. On the **VPS as root**, run this command and paste that line at the prompt:

```bash
read -r -p 'Public key: ' public_key
```

In the same VPS shell, install the key with a destination restriction:

```bash
keyfile=/home/docklight-tunnel/.ssh/authorized_keys
printf 'restrict,port-forwarding,permitopen="127.0.0.1:8081" %s\n' "$public_key" >> "$keyfile"
chown root:root "$keyfile"
chmod 644 "$keyfile"
ssh-keygen -lf "$keyfile"
```

The installed **user key fingerprint** must match `vps_key.pub`. Root owns the path so the account can read its authorized keys but cannot replace them. No SSH reload is needed for key changes.

## 4. UI host: verify the server and test forwarding

From the UI Compose directory, collect a candidate host key:

```bash
ssh-keyscan -p 2222 -t ed25519 vps.example.com > ui-ssh/known_hosts.candidate
ssh-keygen -lf ui-ssh/known_hosts.candidate
```

Compare the SHA-256 fingerprint with the **host fingerprint from step 2**. A scan alone does not establish trust. Stop if the fingerprints differ or the scan returns unexpected keys.

Only after a match, run these tests in the same Bash session:

```bash
mv ui-ssh/known_hosts.candidate ui-ssh/known_hosts
chmod 600 ui-ssh/known_hosts
ssh_opts=(-F /dev/null -p 2222 -i ui-ssh/vps_key -o IdentitiesOnly=yes
          -o BatchMode=yes -o StrictHostKeyChecking=yes
          -o UserKnownHostsFile=ui-ssh/known_hosts)
target=docklight-tunnel@vps.example.com

printf 'GET /healthz HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n' |
  ssh "${ssh_opts[@]}" -W 127.0.0.1:8081 "$target"
```

Expect `HTTP/1.1 200 OK` and `ok`. Now verify that both of these commands **fail**:

```bash
ssh "${ssh_opts[@]}" "$target" whoami
ssh "${ssh_opts[@]}" -W 127.0.0.1:2222 "$target"
```

The first should reject the session without printing a username. The second should report `administratively prohibited`. Authentication failure does not prove either restriction works. From another machine, also verify that the VPS public address does not accept connections on port 8081.

## 5. UI host: connect Docklight

Add `./ui-ssh:/data/ssh:ro` to the **UI service's existing volumes**. The UI needs outbound access to SSH. If you use the [local Compose example](docker.md#local-ui-and-agent), the relevant settings become:

```yaml
services:
  docklight:
    volumes:
      - ./ui-data:/data
      - ./ui-data/hosts.yml:/data/hosts.yml:ro
      - ./ui-ssh:/data/ssh:ro
    networks: [management, outbound]
```

Append this entry to the existing `hosts:` list in `ui-data/hosts.yml`. Keep your existing master. Transfer the VPS token over a trusted channel and replace the placeholder with the literal value after `AGENT_TOKEN=`. Keep this file private and out of Git.

```yaml
  - id: vps
    name: Example VPS
    url: http://127.0.0.1:8081
    token: REPLACE_WITH_THE_VPS_AGENT_TOKEN
    ssh:
      url: ssh://docklight-tunnel@vps.example.com:2222
      key_file: /data/ssh/vps_key
      known_hosts_file: /data/ssh/known_hosts
```

The outer `url` is reached **from the VPS**. It must match `PermitOpen` exactly. The nested `ssh.url` is reached **from the UI**. No `allow_http` flag is needed for a literal loopback address over SSH.

Outside active maintenance, recreate only the UI to load the new mounts and credentials. This signs out existing sessions.

```bash
docker compose config -q &&
  docker compose up -d --no-deps --force-recreate docklight
```

Sign in and select **Example VPS**. Confirm that the inventory shows the remote containers. Unlike `/healthz`, this verifies agent authentication.

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| `Permission denied (publickey)` | Compare the user key fingerprints in step 3. Check for a missing or wrapped key line, inspect `namei -l /home/docklight-tunnel/.ssh/authorized_keys`, and review `journalctl -u ssh --since "10 minutes ago"` on the VPS. |
| `administratively prohibited` for the agent | Check both `PermitOpen` and `permitopen`. `localhost` and `127.0.0.1` are different SSH destinations. |
| Host key verification fails | Verify the hostname, port and host fingerprint through a trusted VPS session. Never disable verification. |
| CLI test passes but the UI fails | Check the UI's outbound network, read-only mount and file permissions. For authentication errors from the agent, check the VPS token. Restart the UI after editing credentials or `known_hosts`. |

See [Remote hosts over SSH](docker.md#remote-hosts-over-ssh) for connection retries, credential options and maintenance behavior.
