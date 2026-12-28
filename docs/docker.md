# Docker deployment

## Local UI and agent

Use a Compose root such as `/srv/compose`, containing existing project folders and the Docklight project itself. Mount that root **at the identical absolute path inside the agent**. The agent uses Docker Compose labels to locate the original project directory, Compose files and service names. Identical paths preserve relative binds, `.env`, includes and extra configuration files without rewriting them.

Generate a separate token for each agent with `openssl rand -hex 32`. In `/srv/compose/docklight/.env`, set:

```dotenv
ADMIN_PASSWORD=replace-with-a-strong-password
AGENT_TOKEN=replace-with-a-different-random-secret-at-least-32-characters
```

Create `/srv/compose/docklight/ui-data/hosts.yml`, readable only by the user running Docklight:

```yaml
hosts:
  - id: local
    name: Local Docker
    url: http://docklight-agent:8081
    token: replace-with-the-same-AGENT_TOKEN
    allow_http: true # Only the private local Docker network; no published agent port.
```

Secrets in this YAML are literal; environment substitution is not performed. Mount it read-only and restart the UI after changing hosts. Host configuration intentionally stays in an administrator-owned file rather than exposing credentials through the browser.

With JavaScript enabled, changing the Docker host connects immediately and clears confirmations. **Reconnect** reloads the selected host on demand. Without JavaScript, follow **Load the server-rendered dashboard** and use **Reconnect** to apply your selection. Dashboard links and form submissions keep you in the server-rendered view.

If Docklight cannot verify operation status, you can still inspect available inventory. Use **Reconnect** before making changes. If an older tab prompts you to reload after an upgrade, reload the tab to view the result without submitting the action again.

Review **Target** before acting on a container. **Service** targets all replicas of one service. **Whole stack** targets existing services in the project: **Build** applies only to services with a `build:` definition and **Upgrade** only to those without one. **This container** supports Start, Stop, Restart and Delete stopped. For management containers, **Update** always targets all replicas of the Compose service. Use Space to toggle a confirmation checkbox, then activate the intended button. With JavaScript enabled, changing the target or detecting a replaced replica during refresh clears the affected confirmation.

Progress appears above the lists even when output is hidden or inventory is unavailable. While a request is pending, the target and confirmation are locked. You can still change hosts. A late response identifies the original host and links back to it while the current host's job status remains visible. If you move focus while waiting for acceptance or the result fails to load, use **View accepted operation and refresh controls** to open the accepted job without resubmitting it. If the outcome is uncertain, reconnect after the warning appears and check host state before retrying.

Maintenance is available only on the configured master host. Its header shows the coordinator name and build commits instead of a host picker or Reconnect button. Use **Selected hosts** to choose maintenance targets. The host selection and **Skip offline devices** setting are locked during a run and its recovery. Each step identifies the host, role and Compose project/service. Older agents supply a container name instead; older saved runs may show a short container ID. **Refresh maintenance status** reloads the page and remains available during an ownership conflict.

Expand **Builds** in the page header to read or copy both full commit hashes. **Agent** identifies the selected host's agent, and **UI** identifies the UI server. Agent updates appear after the next successful inventory refresh or Reconnect. Maintenance uses the coordinator's cached agent metadata and updates the label through status polling without fetching inventory. Failed connections show `unavailable`; older agents and builds without revision metadata show `unknown`.

Save `/srv/compose/docklight/compose.yml`:

```yaml
services:
  docklight:
    image: ghcr.io/adamcsk1/docklight:latest
    labels:
      io.docklight.role: ui
    ports:
      - "127.0.0.1:7070:8080"
    environment:
      ADMIN_PASSWORD: ${ADMIN_PASSWORD:?required}
      COOKIE_SECURE: "true" # Use HTTPS through a reverse proxy.
      IMAGE_UPDATES_ENABLED: "${IMAGE_UPDATES_ENABLED:-false}"
      IMAGE_UPDATES_INTERVAL: "${IMAGE_UPDATES_INTERVAL:-6h}"
      IMAGE_VERSIONS_ENABLED: "${IMAGE_VERSIONS_ENABLED:-false}"
      IMAGE_VERSION_SCOPE: "${IMAGE_VERSION_SCOPE:-major}"
      IMAGE_VERSION_PRERELEASES: "${IMAGE_VERSION_PRERELEASES:-false}"
      FLEET_ENABLED: "${FLEET_ENABLED:-false}"
      FLEET_INTERVAL: "${FLEET_INTERVAL:-60s}"
      HEALTH_NOTIFICATIONS_ENABLED: "${HEALTH_NOTIFICATIONS_ENABLED:-false}"
    volumes:
      - ./ui-data:/data
      - ./ui-data/hosts.yml:/data/hosts.yml:ro
    networks: [management]
    restart: unless-stopped
    stop_grace_period: 20s # Allows the UI's ten-second HTTP/worker shutdown budget.
  docklight-agent:
    image: ghcr.io/adamcsk1/docklight-agent:latest
    labels:
      io.docklight.role: agent
    environment:
      AGENT_TOKEN: ${AGENT_TOKEN:?required}
      STACKS_ROOT: /srv/compose
      BUILDX_CONFIG: /data/buildx # Writable Buildx state, separate from registry credentials.
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /srv/compose:/srv/compose:ro
      - ./agent-data:/data
    networks: [management, outbound]
    restart: unless-stopped
networks:
  management:
    internal: true
  outbound: {}
```

The agent needs outbound access to pull images. The internal management network keeps its HTTP endpoint private. The UI has no Docker socket or Compose mount. For local HTTP testing only, set `COOKIE_SECURE: "false"`; otherwise use HTTPS at your reverse proxy.

Run `docker compose up -d` from the project directory. No automatic pulling/building occurs during start, stop, restart or recreate actions. Newly created stacks must be deployed using the CLI first: Docklight manages existing containers, not unstarted Compose folders. A deleted container disappears from Docklight; deploy it again from the CLI if needed.

**Restart** uses `docker container restart` and preserves the container ID, image and configuration. Choose a running container and check the target: **Service** is the default for available Compose projects. The agent rejects any scope that includes a protected container. Service and stack restarts include only running service replicas. To restart a one-off `docker compose run` task, choose **This container**. The operation fails if no eligible container is running. Older agents do not advertise Restart, so update the agent if the button is missing.

Restart is unavailable for containers created with `--rm` or a negative stop timeout (`--stop-timeout=-1`). With `--rm`, Docker can delete the container and its anonymous volumes if startup fails. With a negative timeout, Docker can wait indefinitely for shutdown and block other operations on the host. The agent rejects the whole operation before restarting the first replica if either setting applies to any selected running replica. Stopped containers and one-off tasks excluded from a group restart do not trigger these checks.

The agent rechecks each selected running container immediately before restarting it. It skips containers that have stopped or paused and stops the operation if it cannot verify a target's ID and name. Earlier restarts are not rolled back. Docker has no atomic running-only restart: if a process exits between the final check and Docker receiving the restart command, Docker can start it again.

After ten minutes the agent stops issuing new restarts. Docker can still be finishing a restart, so the agent keeps the host locked until that command returns. If the deadline prevents a remaining replica from restarting, the job reports a failure.

## Fleet monitoring

Set `FLEET_ENABLED=true` in the Compose project's `.env` and mark one host `master: true` in `hosts.yml`. Run `docker compose up -d docklight` to apply the UI settings. Monitoring is off by default. `FLEET_INTERVAL` defaults to `60s` and accepts durations from `15s` to `1h`. Use an agent with `GET /v1/fleet` support on each host. Older agents remain manageable but report unsupported monitoring.

The UI reads up to four agents concurrently with a 15-second deadline per host, waits for the cycle to finish, then waits one interval. The authenticated endpoint inspects containers without loading resources, parsing Compose files, reading logs or contacting registries. The UI checks agent and Docker identities against background ownership verification, groups aliases of the same daemon and keeps the last successful snapshot in memory. A host is offline only if every known route fails to connect. A missed refresh does not erase the snapshot. If either identity changes, the UI discards cached and in-flight readings for that route, even if the original identity returns before the next poll. Data older than three intervals is stale.

Open **Fleet** to see a read-only overview, filter hosts and containers, and follow a container name to its management page. When image checks are enabled, Fleet uses the newest matching cached result for each deployed container across verified routes to the same agent and Docker daemon. Totals cover all online hosts, even with filters applied. Offline, unsupported, stale and unverified hosts do not contribute container counts. **Refresh fleet** reads the latest cache without contacting agents. Automatic refresh pauses while the tab is hidden or focus is inside the results.

### Health incidents

Fleet distinguishes current symptoms from persistent incidents. The UI opens an incident after three consecutive connectivity failures for a previously verified host, two consecutive unhealthy checks, or three observed automatic restarts within ten minutes. A missed poll breaks consecutive checks, but the UI can still compare restart counters within that window for the same container and agent. A previously running container that exits with a nonzero code triggers an unexpected exit; Docker's explicit OOM flag takes precedence. After missed polls, the UI compares exits and OOM kills against the last valid snapshot, even after the restart window expires. The first snapshot establishes the baseline for exits and restart counters. Long polling intervals can miss short-lived problems; use the default one-minute interval for restart monitoring.

Two consecutive valid recovery samples resolve an incident. An unavailable agent, a missing health result or an ownership failure cannot establish recovery. A restart loop must first go ten minutes without a change in the restart counter. Detection and recovery use the time each host was checked, so a slow response from another host cannot shift the window. A change first seen after a monitoring gap or UI restart starts a new ten-minute window. Replaced containers are retired without a recovery. Compose one-offs, Docklight updater helpers and containers labeled `io.docklight.monitor=false` are excluded from detection. Management activity resets container baselines. The dashboard still counts all containers.

Active incidents, verified host bindings and up to 500 recoveries from the last 30 days are stored in the UI database. The latest 20 recoveries appear on Fleet. If a database write fails, the UI keeps pending changes in memory and retries on subsequent polls. Restarting the UI clears pending streaks and unsaved changes, but preserves saved incidents. When several routes reach the same Docker daemon and agent, open incidents follow the working route. Maintenance suppresses detection across all aliases of the targeted Docker hosts. Hosts skipped as offline remain monitored.

If you change a host's connection settings, rename its ID or swap two host IDs, the UI keeps active incidents with their original hosts while it verifies the new routes. A connection, TLS or authentication failure at a new address cannot establish or hide an outage on the original host. A verified alias that responds but cannot inspect containers prevents an offline alert without counting as a recovery.

When an ownership check detects a different Docker daemon or agent, the UI saves the change immediately. Even after a UI restart, the route needs a fresh verified fleet snapshot before it can establish another outage. A confirmed replacement does not inherit the old incidents or report them as recovered.

### Health notifications

Set `HEALTH_NOTIFICATIONS_ENABLED=true` alongside `FLEET_ENABLED=true` in the Compose project's `.env`. For an existing deployment, copy the three monitoring entries from the UI's `environment` section above into your Compose file. Configure at least one of [email](#email-smtpyml) and [MQTT](#mqtt-mqttyml). To reach external services, set `networks: [management, outbound]` on the UI service in the example, then run `docker compose up -d docklight`. Image checks can stay disabled. With only fleet monitoring enabled, `mqtt.yml` does not require an image update `topic`.

Email groups new events into a digest. MQTT publishes non-retained QoS 1 JSON to `docklight/health/events`. The `type` is `host_offline`, `container_unhealthy`, `container_restart_loop`, `container_exited`, `container_oom_killed` or `incident_resolved`. A recovery keeps the original `kind` and `incident_id`. Each event has a stable `id`, UTC `at`, host ID and name, and container ID and name when applicable.

The UI records successful deliveries per channel and retries pending events on subsequent collection cycles while the incident or its recovery is retained. A failed MQTT event does not block unrelated incidents. Each recovery waits for its own opening event to be acknowledged. If a database write fails after delivery, the UI keeps the acknowledgement in memory and retries the write before sending more events. A crash before that write succeeds can cause a duplicate; use `id` for deduplication.

Only incidents opened with notifications enabled are eligible. Delivery pauses without verified master ownership. Before each email digest and MQTT message, the UI checks the latest cached route and confirms that the incident is still active or retained in recovery history. A failed authentication, TLS or identity check pauses delivery for that route. A previously verified remote can still trigger an offline alert while unreachable. After an identity change, retries on that route wait for a fresh verified fleet snapshot, even if the original agent returns and the UI restarts between polls. Retries through another route use its current host ID and name only if both the Docker daemon and agent identities match.

## Container health

On **Containers**, a stack can show `4/4 running` and `1 unhealthy` at the same time. The running count describes processes. The unhealthy count includes only running containers whose Docker health check reports `unhealthy`. Expand a group to see each container's status. **Starting** means Docker is still checking, **No health check** means the check is absent or disabled, and **Health unknown** means the result is unavailable, including on older agents.

**Automatic restarts** counts restarts triggered by Docker's restart policy. A manual start or restart resets the counter to zero. Select **Reconnect** to refresh the count and uptime.

Start and finish times are shown in UTC when available. Exited, dead or restarting containers can show an exit code, including zero. **OOM killed** appears only when Docker reports an out-of-memory kill. Exit code 137 alone does not establish the cause. The agent does not send health check commands or probe output to the UI.

### Docklight's own health checks

Both Docklight images include a Docker `HEALTHCHECK`, so the Compose examples inherit it without a service-level `healthcheck:` block. The UI probe requests its unauthenticated `GET <BASE_URL>/healthz` endpoint and succeeds when it returns a successful HTTP response; this verifies HTTP responsiveness, including the configured listen address and normalized base path. The endpoint itself returns only `ok`. The agent probe requests `GET /healthz` on its effective listen address and runs `docker info`, verifying both its HTTP API and access to the mounted Docker daemon. The health endpoints return no inventory, tokens, host configuration or maintenance state. These checks do not prove that every application managed by Docklight is healthy.

Existing containers do not gain health checks until their new images are pulled and the containers are recreated. Using the service names from the example above, update only the agent with:

```sh
docker compose pull docklight-agent
docker compose up -d --no-deps docklight-agent
```

To enable health checks on both the UI and agent, pull and recreate both services instead:

```sh
docker compose pull docklight docklight-agent
docker compose up -d --no-deps docklight docklight-agent
```

Inspect health with `docker ps`, or see the current status and recent probe results with `docker inspect --format '{{json .State.Health}}' <container>`. A starting or unhealthy management service delays coordinated maintenance; a healthy result removes the earlier warning that application health could not be verified.

If coordinated maintenance reports `update target unavailable or unhealthy`, the message lists each failing check: container state, health status, missing Compose service metadata, or the agent's update diagnostic. Inspect the named container on the affected host with `docker inspect --format '{{json .State}}' <container>`. Resolve the reported condition before retrying; `starting` is not yet healthy. A container without a health check remains eligible if the other checks pass. Missing Compose metadata requires checking the agent's mounted Compose files and environment, not disabling health checks.

## Container ports

Expand **Ports** under a container name to see the host address and port followed by the container port and protocol. For example, `[::]:8080 → 80/tcp` shows a binding on all IPv6 interfaces of the Docker host. These are Docker's current bindings, including dynamically assigned ports. They are not links or reachability checks.

**IPv4 routed (no host port)** and **IPv6 routed (no host port)** mean Docker publishes the port directly on the container's address for that IP family. A port can have an IPv4 host binding and a routed IPv6 publication at the same time.

**No host binding** means Docker reports an exposed port without a host binding or routed publication. This can happen when a container is stopped. **Host network** means the container shares the host's network namespace. Docker does not provide per-container port mappings in that mode.

## Container logs

On **Containers**, expand **More actions** and choose **View logs**. Protected and read-only rows show the link directly. Logs always come from the selected container, even when **Target** is set to **Service** or **Whole stack**. The viewer works for stopped containers while Docker retains their logs. If the link is missing, check that the agent is up to date.

Choose the last 100, 500 (default) or 1,000 lines of standard output and standard error. **Timestamps** adds Docker's timestamps. Each snapshot is limited to 256 KiB; a notice marks earlier output dropped to fit. Following fetches a new snapshot three seconds after the last one finishes, so busy containers can produce more lines than the viewer shows between reads. Scroll up or select **Pause logs** to stop polling. **Jump to latest** resumes it. Closing the viewer or changing hosts stops reads. Without JavaScript, choose **Refresh logs** to apply options and read the latest snapshot.

**Filter lines** matches text in the browser, ignoring case. **Copy** and **Download** use only the visible log lines. The truncation notice stays visible above the output even when no lines match. Logs may contain sensitive application data. Docklight does not save these snapshots in job history, the database or the offline cache. Docker's logging and retention settings still apply.

While a change to the line limit or timestamps is loading, Copy and Download are disabled. If the read fails or you pause it, the viewer restores the settings of the last successful snapshot and keeps that output visible.

For containers with a terminal (TTY), Docker can mix logging-driver errors into application output. Docklight verifies messages that look like these errors. If it cannot confirm they came from the application, the viewer pauses, keeps the last successful snapshot and shows an error above the filter results. Select **Jump to latest** to retry.

If logs are unavailable, check the selected agent and confirm that `docker logs --tail 100 <container-id>` works on that host. Some logging drivers cannot read logs locally. A recreated container has a new ID; reconnect and open its logs from the new row.

## Removing unused resources

Open **Cleanup** to manage Images, Volumes and Networks. Each provides **Remove all unused**, with a required confirmation checkbox. The count excludes protected resources and anything referenced by a container, including stopped containers. Empty cleanup controls are disabled. Cleanup applies only to the selected host and resource type; individual deletion remains available.

An inventory refresh clears both individual and bulk volume confirmations. Docker can reuse a volume name, so review the refreshed list and confirm again before deleting volumes.

The agent takes a fresh candidate snapshot when the job starts, then rechecks each resource immediately before non-force removal. Resources created after that snapshot are excluded. External Docker clients can still race cleanup; Docker may refuse a removal. A stored Compose file without an existing container does not count as a reference. **Unused volumes may contain valuable data: deleting them permanently destroys that data. Back up anything you need first.** Images may need to be pulled or rebuilt, and removed networks may need to be recreated before a future deployment.

Cleanup uses the existing serialized job and output panel. Output lists deletions, skips and failures, followed by totals including unprocessed candidates. Individual removal failures do not prevent attempts on the remaining candidates, but the job finishes as failed. Cancellation, timeout or inability to verify current references stops cleanup. Successful deletions are not rolled back. Inventory refreshes after completion; an older agent rejects this new operation without performing cleanup, so update the agent as well as the UI.

## Remote hosts and TLS

Run only `docklight-agent` on each remote host, with its own socket, identical-path Compose root mount and independent token. Publish its port only on a private interface/firewall allowlist reachable by the UI.

Set `TLS_CERT` and `TLS_KEY` to mounted PEM certificate/key paths. Both are required together. Use a certificate valid for the agent's DNS name or IP. Example host entry:

```yaml
  - id: pi
    name: Raspberry Pi
    url: https://pi.example.internal:8081
    token: independent-random-agent-token-at-least-32-characters
    ca_file: /data/certs/homelab-ca.pem # Optional private CA; public CAs work by default.
```

Alternatively, use HTTPS termination in a trusted reverse proxy, with an isolated connection from proxy to agent. Outside the SSH transport described below, plain HTTP requires explicit `allow_http: true` and must be confined to an isolated local Docker network or encrypted VPN. Never send bearer tokens across an unencrypted LAN or the internet.

The UI refuses agent redirects, preventing credentials from being forwarded elsewhere. Keep host files, TLS keys, tokens and backups private. UI sessions expire after 24 hours or when the UI restarts, including during self-updates. Sign in again to check progress. When upgrading, remove `SESSION_SECRET` from Compose and your environment file. Keep the existing UI database.

### Remote hosts over SSH

For a complete Ubuntu example, including account creation and tests for allowed and denied connections, follow the [SSH setup guide](ssh-setup.md).

The UI can carry agent HTTP or HTTPS directly through SSH. No SSH sidecar, local forwarded port, Docker bridge IP, VPN route or external SSH executable is needed. The SSH endpoint is the VPS's reachable address; the agent URL is resolved and connected **from the SSH server**, so `127.0.0.1` below means the VPS, not the UI container.

The UI needs outbound network access to the VPS SSH port. If using the internal management network from the local Compose example, also attach the UI to its existing `outbound` network with `networks: [management, outbound]`; do not expose the agent's HTTP port publicly.

Add this entry to the existing `hosts:` list, keeping the home agent as the sole `master: true`:

```yaml
  - id: vps
    name: VPS
    url: http://127.0.0.1:8081
    token: replace-with-the-VPS-agent-token-at-least-32-characters
    ssh:
      url: ssh://docklight-tunnel@VPS_PUBLIC_IP:4444
      key_file: /data/ssh/vps_key
      known_hosts_file: /data/ssh/known_hosts
```

The SSH port defaults to 22 when omitted. Choose exactly one of `key_file` or `password_file`; `known_hosts_file` is always required. Files are loaded at UI startup; restart the UI after changing them. Encrypted private keys, SSH-agent authentication, keyboard-interactive authentication and `~/.ssh/config` are not supported. Passwords in the SSH URL or directly in YAML are rejected. The agent token remains required.

HTTP without `allow_http` is accepted only when the SSH agent URL uses a literal loopback IP, such as `127.0.0.1` or `[::1]`, not the DNS name `localhost`. SSH protects traffic only as far as the SSH server: for an agent on another machine use HTTPS, or explicitly set `allow_http: true` only for an isolated network beyond that server. HTTPS agents still require a valid TLS certificate and can use `ca_file` as usual. Redirects are never followed, and SSH failures never fall back to direct HTTP.

To use a password instead of a key, replace the `ssh` block above with:

```yaml
    ssh:
      url: ssh://docklight-tunnel@VPS_PUBLIC_IP:4444
      password_file: /data/ssh/vps_password
      known_hosts_file: /data/ssh/known_hosts
```

Store a strong, unique password in that private file, with no trailing newline, carriage return or NUL character. An empty file is rejected; spaces are preserved exactly. Mount it read-only and restrict file permissions to the UI's operating-system user. Never reuse the VPS administrator password, put the secret in command-line arguments, or commit it or its backups. Password authentication still requires a verified SSH host key and the separate agent token; a dedicated Ed25519 key is recommended.

On the VPS, publish the agent only on the host's loopback interface. Merge into the existing agent service, preserving its token, socket, stack mounts, `/data` volume and outbound network:

```yaml
ports:
  - "127.0.0.1:8081:8081"
```

For this HTTP endpoint, leave `TLS_CERT` and `TLS_KEY` unset and keep the agent's default `ADDR=:8081` **inside its container**. The loopback binding is on the Docker host, not inside the agent container. Ensure no other port publication or reverse proxy exposes this agent. Use a current Docker release: releases before 28 have a documented localhost-publishing exposure to other machines on the same layer-2 network. Other trusted local processes and containers sharing the agent's network may still reach it; the token is not optional.

Create a dedicated Ed25519 key on the home host, outside Git, and mount the directory read-only into the UI (for example `./ui-ssh:/data/ssh:ro`). Keep the private key readable only by the UI's operating-system user. Install only its public key in the dedicated VPS account's `authorized_keys`, with these options before the key:

```text
restrict,port-forwarding,permitopen="127.0.0.1:8081" ssh-ed25519 PUBLIC_KEY
```

Restrict that account in the VPS SSH server configuration as well:

```text
Match User docklight-tunnel
    AuthenticationMethods publickey
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    AllowTcpForwarding local
    AllowStreamLocalForwarding no
    PermitOpen 127.0.0.1:8081
    AllowAgentForwarding no
    X11Forwarding no
    PermitTTY no
    PermitTunnel no
    MaxSessions 0
```

`MaxSessions 0` blocks shell, command and subsystem sessions without blocking forwarding. Do not grant this account Docker-group membership or sudo. Validate the SSH server configuration before reloading it, keep existing administrator access open, and do not change the server's SSH port solely for Docklight. Account provisioning and reload commands depend on the VPS OS. If the agent URL uses another address, change both `PermitOpen` restrictions to that exact address and port.

For password authentication, replace only `AuthenticationMethods publickey` with `AuthenticationMethods password` and `PasswordAuthentication no` with `PasswordAuthentication yes` **inside this dedicated account's `Match User` block**. Keep all other restrictions, including `KbdInteractiveAuthentication no` and `MaxSessions 0`. Do not enable passwords globally. The `authorized_keys` restrictions apply only to key logins, so password mode depends on the full SSH-server restrictions above. Verify the effective per-account SSH configuration before reloading; do not weaken existing administrator authentication or MFA requirements.

Populate `known_hosts` with the server's public host key and verify its SHA-256 fingerprint against `/etc/ssh/ssh_host_ed25519_key.pub` through an already trusted administrator session or VPS console. `ssh-keyscan -p 4444 -t ed25519 VPS_PUBLIC_IP` can collect a candidate key, but **does not verify it**. Non-default ports require a `[VPS_PUBLIC_IP]:4444` entry; standard `known_hosts` hashed names are supported. Unknown or changed host keys fail closed. Never disable host-key checking or copy the VPS's private host key to the UI.

Connections open on demand with a ten-second TCP/SSH/forwarding budget. Connection setup runs one at a time per host. After a failed SSH handshake, including rejected credentials, the UI waits one minute before retrying that host. The delay doubles after each failure up to 15 minutes and resets after a successful handshake or UI restart. Maintenance treats the delay as a verification failure.

HTTP keep-alive reuses each SSH-backed connection; concurrent HTTP connections use independent SSH sessions. TCP keepalives detect dead peers, idle connections close after one minute, and subsequent requests reconnect when necessary. Existing 45-second agent request and 35-second response-header limits remain in effect. Shutdown cancels background work and waits for HTTP handlers and all background workers within a shared ten-second budget before closing idle transports and the database. A timeout is reported and forces process exit instead of racing database cleanup against unfinished workers; it does not guarantee their last writes. Allow a longer container stop grace period, such as the example's 20 seconds.

There is no new replay of mutating requests: if a connection fails after submission, reconnect and inspect the operation before retrying. A failed non-master SSH host does not block healthy hosts' image checks; master/ownership safeguards still apply. Maintenance cannot skip SSH handshake, authentication, host-key or forwarding policy failures as offline hosts. A failure to establish the TCP connection remains an offline condition.

Maintenance fingerprints include SSH endpoints, credential and trust-file paths, and a SHA-256 digest of the entire `known_hosts` file loaded at startup. Even a comment or another host's key in a shared file changes the fingerprint. After restart, a mismatch blocks lease renewal and recovery of an interrupted run. Schedule trust changes outside maintenance and verify any unexpected change before recovery. SSH private key and password contents are excluded. Existing direct-host fingerprints are unchanged.

Before relying on the deployment, verify inventory and authenticated actions, reject an incorrect token and untrusted SSH host key, confirm recovery after SSH interruption and UI replacement, and check from another machine that the agent port is not publicly reachable. This setup requires only the existing VPS SSH port to be reachable from the UI; the Pi and phone WireGuard configuration is unchanged.

### Generate an agent certificate

For a private deployment without an existing certificate authority, generate a self-signed certificate using OpenSSL. Run these commands from the agent's Compose directory on Linux or inside WSL on Windows. For example, `C:\docker\docklight-agent` is `/mnt/c/docker/docklight-agent` in WSL. Replace the example DNS name and IP with the address(es) the UI will actually use to reach this agent, preferably through a VPN. The URL must match a Subject Alternative Name (SAN); setting only the certificate's common name is not sufficient.

```bash
umask 077
mkdir -p certs
openssl req -x509 -newkey rsa:3072 -sha256 -nodes -days 365 \
  -keyout certs/agent.key \
  -out certs/agent.crt \
  -subj "/CN=docklight-agent" \
  -addext "subjectAltName=DNS:pi.example.internal,IP:192.0.2.10" \
  -addext "basicConstraints=critical,CA:TRUE"
```

Merge these settings into the existing agent service, keeping its token, socket, stack-root and data configuration:

```yaml
environment:
  TLS_CERT: /certs/agent.crt
  TLS_KEY: /certs/agent.key
volumes:
  - ./certs:/certs:ro
```

Copy **only `agent.crt`**, over a trusted connection, to the UI host as `./ui-data/certs/pi-agent.crt` (using the UI data mount from the example above). In the UI's `hosts.yml`, set the corresponding host's `url` to `https://pi.example.internal:8081` (or the IP included in the SAN), and `ca_file` to `/data/certs/pi-agent.crt`. The `ca_file` path is inside the UI container, not the agent. Never copy the private `agent.key` to the UI or commit it to Git.

On the agent host, apply the TLS configuration with `docker compose up -d --force-recreate docklight-agent`. On the UI host, run `docker compose restart docklight` after installing the trusted certificate and updating `hosts.yml`.

The certificate expires after one year. Renew it before expiry and replace it if the connection address changes to one not listed in the SAN; update the UI's trusted certificate and restart both components when replacing it. On Windows-mounted directories, also restrict the private key using Windows file permissions; WSL `umask` alone does not guarantee restrictive NTFS permissions. TLS encrypts and authenticates the connection but does not replace the agent token, VPN or firewall restrictions.

## Updates and private registries

### Operation continuity

Once an agent accepts an ordinary operation (including Compose upgrade/build), it owns execution. Closing a tab, refreshing a page or restarting the UI does not cancel that accepted job. Reopening the selected host restores the agent's active job, or its latest retained result, and reads current inventory. Browser or UI failure before acceptance does not prove that a job started: reconnect and inspect the restored state before retrying.

Update agents before the UI to enable automatic job rediscovery and replay-safe ordinary submissions. Older agents still accept ordinary operations and explicit job links, but do not provide the new recovery guarantees. Agents retain at most 100 completed jobs, apart from jobs protected by an active maintenance run; replay protection ends when a job is pruned. Restarting the agent itself during an ordinary operation is not equivalent to restarting the UI: the agent reports an unknown outcome rather than automatically repeating Docker commands.

### Coordinated maintenance

Add `master: true` to **one host entry** in the coordinating UI's `hosts.yml` (inside the existing `hosts:` list). Omitted means `false`. More than one master blocks UI startup with the conflicting host IDs; no master keeps normal individual management available without bulk maintenance.

```yaml
hosts:
  - id: main
    name: Main server
    url: https://main.example.internal:8081
    token: replace-with-a-random-agent-token-at-least-32-characters
    master: true
  - id: vps
    name: VPS
    url: https://vps.example.internal:8081
    token: replace-with-a-different-random-token-at-least-32-characters
```

Upgrade all agents individually to a maintenance-capable version before enabling this feature. Back up the UI SQLite database and agent data directories first. Older UI releases that only support the sessions-only schema cannot open the upgraded database. Keep the backup for a manual downgrade. Do not share one UI database between concurrent UI processes, or clone it into an independent coordinator: its persisted coordinator identity must be unique. Independent UIs should use their own data volumes and omit `master` unless they are the designated coordinator.

The **Maintenance** screen appears only while the master host is selected. Its host status is a timestamped background snapshot; reading pages does not run fleet verification. Ordinary operations do not wait for unrelated hosts, but known conflicts and active reservations still block mutations. One confirmation starts remote agents, then the main agent, then other discovered UI services, and finally the coordinating UI. Targets are labeled, Compose-managed services on configured hosts, not every installation on the network. Host aliases and UI replicas are deduplicated; multiple agent containers on one Docker host are rejected. The coordinating UI must run on the master host and use Docker's default container hostname, or set `UI_CONTAINER_ID` to its full container ID (or a unique prefix of at least 12 characters) when using a custom hostname. A fixed container ID override must be updated after replacement; prefer the default hostname.

Preflight verifies all hosts and update configurations before acquiring host reservations. No update starts until all reservations are acquired. A failed or uncertain agent blocks all UI updates. Other UI failures block replacement of the coordinating UI. Successful updates remain installed; there is no automatic rollback. Pulling an already-current image or a pinned digest can leave the image unchanged, which is reported explicitly. Docker health checks are verified when configured; current Docklight images configure them as described above. For other images or older Docklight containers without health checks, only running state and image/build metadata are verified, not application health.

Progress and job identities survive UI/agent replacement and browser closure. After UI replacement, sign in again and open **Maintenance** to check the existing run. With JavaScript, progress refreshes automatically while you're signed in; without it, use **Refresh maintenance status**. Failed runs offer **Retry / reconcile maintenance**. Verified successes are not submitted again; uncertain jobs retain their original idempotency key. After 15 minutes without verified progress on an update, the run requires attention instead of assuming success. Restore the original host configuration before recovering an interrupted run; it must not silently retarget another machine.

The fleet scheduler still runs in the UI service. If that service stops, already accepted agent jobs continue, but subsequent fleet steps wait for the UI to restart and recover its durable state. This is not an agent-hosted fleet orchestrator.

#### Master conflicts and recovery

Agents persist the coordinator and master-host identity in their data directories. A competing registration on a shared agent blocks the claimant's normal management UI and all its mutation requests, with an authenticated conflict screen. A previously detected conflict stays blocked while a host is unreachable. Login/logout, job status and diagnostics remain accessible. Ordinary UIs without a master make no claim; normal authenticated access remains possible outside active maintenance reservations. Master registration is coordination metadata, not an additional authentication mechanism: administrators holding an agent token still control that agent.

Conflict detection requires shared agents. Disjoint host lists cannot discover one another without a shared registry. Registrations do not expire just because a UI is offline. Active runs renew two-minute host leases; expiration never overrides an active or uncertain update helper. Do not delete ownership/job files to bypass a running helper.

For a permanently removed coordinator, **stop or disable its master configuration first**. An administrator can inspect `GET /v1/maintenance` using the existing agent bearer token. To clear an abandoned registration, send the exact reported owner identity with explicit confirmation:

```bash
curl --fail --cacert agent.crt \
  -H "Authorization: Bearer $AGENT_TOKEN" \
  -H 'Content-Type: application/json' \
  --data '{"Operation":"recover","Claim":{"Coordinator":"OWNER_UUID","Master":"REPORTED_MASTER_ID","Name":"REPORTED_OWNER_NAME"},"Confirmed":true}' \
  https://agent.example.internal:8081/v1/maintenance
```

Recovery refuses a live lease or active/uncertain jobs. Inspect the existing helper/job outcome before retrying. Repeat recovery only on affected agents, then reconnect the intended coordinator. A live old coordinator would otherwise register again. For unresolved helper outcomes, inspect Docker helper logs and the durable job record on the host; do not assume a timed-out HTTP request means no update occurred. If the coordinating UI cannot restart, use the master agent's job/helper output and Docker logs for manual repair.

### Locally built application images

**Build** appears for application services with a resolved Compose `build:` section. The agent gets the selected services' build plan with `docker compose build --print` and passes it to `docker buildx bake --metadata-file` to identify each build result. Both commands are required. Only after a successful build does it run `up -d --no-deps --no-build --pull never` for those services. A failed build leaves existing containers running. Deployment failures after a successful build can still affect availability.

Build uses normal Docker caching; it does not force a base-image pull, disable cache, deploy dependencies or clean build cache. The agent needs access to the build context, Dockerfile and any referenced files, normally through the same-path read-only stack mount. SSH forwarding and extra build-secret mounts are not configured by Docklight. Build output is retained with the operation and may contain anything printed by Dockerfile commands; avoid printing secrets.

**Upgrade** pulls and deploys only services without `build:`. In mixed stacks, local services are left untouched. A service containing both `image:` and `build:` uses Build, not Upgrade. Missing or invalid Compose configuration disables build discovery with an explanation; resolved configuration and its diagnostics are not exposed through inventory. Build discovery is reused within each project's inventory request and has a shared five-second budget after basic Docker inventory is collected. Failed or timed-out discovery keeps containers and resources visible. Resource deletion rechecks Docker references without running Compose discovery.

Build jobs allow two hours instead of the usual ten minutes. Mutations remain serialized per host while a build runs. Build does not apply to protected management containers: their dedicated Update action remains registry-based.

Upgrade uses `docker image pull` for each distinct image and platform in the selection. Docklight looks up the digest returned by that pull or by Buildx, never the mutable tag. If it cannot identify the prepared image, deployment stops before `up`. A temporary Compose override pins the local image ID and `--scale` pins each validated replica count. The `io.docklight.compose.image` container label preserves the resolved image reference for inventory and update checks. The original Compose files are not edited.

Before running `up`, the agent checks that the original replicas are still present and that no new replica has joined the selection. After a pull or build it also checks that the selected services' image references, platforms, build definitions and replica settings have not changed during preparation. It resolves profile services by name and checks Compose's generated image names for builds without an explicit `image:`, including compatibility mode. Docklight preserves these names and sets `io.docklight.updates=false` on replacement containers. For existing Compose builds, the agent also skips registry checks when the generated name matches the image's project and service labels. For an explicit `platform:`, the agent resolves the local image with `docker image inspect --platform` before replacement and verifies the selected manifest on each replica. This requires Docker Engine API 1.49 or newer.

After **Upgrade**, **Build** or **Recreate**, the agent checks every selected service replica against the prepared local image ID and the expected replica count. It follows explicit Compose scaling or preserves the existing count, excluding one-off tasks. It rejects zero replicas. Recreate also requires new container IDs. Docker health checks must become healthy within two minutes or the remaining job deadline, whichever comes first. Without a health check, the agent verifies running state and image identity across two observations, not application readiness. A verification failure marks the job failed; inspect the deployed containers before retrying. Docklight does not automatically roll back.

UI and agent image labels protect management containers from ordinary actions. Compose deployments should also set the role labels explicitly as above. Dedicated **Update** actions pull and recreate only the selected UI/agent service through a detached helper. Helpers use the current agent image ID and inherited read-only mounts; they continue running if the agent/UI is replaced. Results are read from the helper after reconnection.

Keep the Docklight deployment and its `.env` within the agent's mounted root. Runtime-only shell variables are not inherited by update helpers; put required Compose substitutions in the project's `.env` or files referenced by Compose. Use matching release tags for UI and agent. Pinned image digests do not advance automatically; edit the Compose configuration outside Docklight to change them.

Custom Compose `--env-file` settings are replayed from container labels, in their original order, for discovery, recreation, builds, upgrades and management updates. These files must remain accessible at their labeled absolute paths within `STACKS_ROOT`; missing files or symlink escapes disable Compose operations rather than silently falling back to `.env`.

For private registries, mount a dedicated Docker CLI configuration into the agent at `/root/.docker:ro`. Helpers inherit this mount. Authenticate that configuration beforehand with `docker --config <directory> login <registry>`. Desktop credential-helper configurations will not work unless the helper exists inside the agent image. Do not mount unrelated host credentials.

Keep `BUILDX_CONFIG: /data/buildx` in both local and remote agent environments. Buildx writes builder state and activity timestamps, so its directory must be writable even when `/root/.docker` is mounted read-only for registry credentials. The existing agent `/data` mount provides persistent writable storage; do not make the credentials mount writable. After changing the environment, recreate the agent with `docker compose up -d docklight-agent` before retrying Build.

After an update finishes, the agent saves its helper logs in the job result, then removes the exited helper so old images can become unused. If cleanup fails or no client reconnects to collect the result, inspect the helper manually (`docker logs docklight-update-...`, then `docker rm docklight-update-...` after it exits). Helpers have `io.docklight.role=updater` and are protected from ordinary Docklight deletion. Cleanup verifies ownership labels and never force-removes a helper.

### Image retention

Before pulling or building, the agent gives each selected service's deployed and protected local images a `docklight-retained:<image-id>` tag. This also protects a restored recovery image whose only tag is about to move. The local alias can appear after a failed or no-op operation. It does not duplicate layers or publish anything. Reserve the `docklight-retained` repository for the agent.

If an external build has already removed the deployed image from the local store, the agent reports the missing image and continues with any earlier recovery target. If the image is still local but cannot be tagged, or the agent cannot verify its absence, deployment stops before the pull or build.

Before Upgrade or Build replaces a service image, the agent records its previous local image ID in `/data/retained-images.json`. Replicas must be running, healthy when checked, and on the same image. An unhealthy deployment cannot replace a known working recovery target. No-op upgrades and recreations do not rotate it. The agent retains one previous image per Compose service after verification. During an interrupted deployment, it can also protect the earlier target until the outcome is verified. Once superseded and unused, an image and its local alias are eligible for explicit cleanup.

Single-image and bulk cleanup both honor these records across agent restarts. Keep the agent data volume persistent. This protects against Docklight cleanup only: external Docker image removal or pruning can still delete a retained image. Retention uses disk space on the agent host; it does not copy image layers or back up volumes.

If repeated deployments leave replicas on different images, the agent protects their shared working fallback and that fallback's own recovery image until a retry passes verification. A failed retry leaves both images protected from cleanup, even after an agent restart. After verification, the agent checks that the fallback is still local before releasing earlier protection. If the replicas have conflicting recovery targets or Docker cannot find their shared fallback, the agent preserves the existing records even if the retry succeeds.

Once all replicas are healthy on the same local image, a new deployment can use it for recovery. If the previous fallback is still unavailable, the agent marks it as `Missing` and keeps its earlier recovery image protected until the new deployment passes verification. The agent then retains only the working image it replaced.

If a retry moves the service to an image with no recorded fallback, the agent keeps earlier recovery images protected from cleanup across further attempts and restarts. It lists these images under `UntilVerified` when they no longer appear in the rollback mappings. They remain protected until a deployment passes verification with a usable fallback or you release the inactive record. This protection does not make them rollback targets for the new image.

Removing a service does not automatically discard its recovery record. After permanent removal, open **Cleanup > Images**, review the project/service and image IDs, confirm and choose **Release protection**. The agent rechecks the record and service absence, including stopped replicas. A matching project and service name blocks release even when Compose files have moved. Release removes only that record. Other services' protection remains in force, and deleting unused images is a separate action.

The agent reads older records without service names and displays their original keys. If a project has inaccessible Compose files, its records and any unnamed records cannot be released. New records include the project/service name and image mappings. Back up `retained-images.json` before downgrading: older agents cannot read these records and block image operations.

If the retention file is unreadable or damaged, the agent blocks image removal and image replacement. Other resources stay visible. Stop the agent and restore `retained-images.json` from a known good backup before retrying.

### Manual image rollback

Open **Roll back service** on a container, review the retained image ID, check the confirmation and choose **Roll back**. This option appears when the agent has a matching recovery record and the image is still local. If an interrupted deployment left replicas on different images, rollback requires one unambiguous recovery image shared by all replicas. Some replicas may already be on it. The confirmation covers each replica and its current image ID. Changes require a refresh and new confirmation. Management containers, one-off tasks and stacks are not rollback targets.

Inventory checks projects with recovery records first. If Compose discovery times out, use **Reconnect**. Each refresh gives a different recovery project first access to the five-second discovery budget. The agent checks projects one at a time and never offers rollback from a cached Compose configuration.

The agent recreates the service with that exact image and the existing replica count, without pulling or building, then verifies it and consumes the recovery record. Rollback uses the current Compose configuration and volumes. It cannot reverse migrations or restore old configuration. The override does not edit your Compose files; a later ordinary Compose deployment can replace the restored image. Check application compatibility and backups first.

### Compatible version suggestions

Set `IMAGE_VERSIONS_ENABLED=true` alongside `IMAGE_UPDATES_ENABLED=true` on the coordinating UI to check for newer stable tags after scheduled and manual image checks. The UI considers full semantic versions such as `1.2.3` and `v1.2.3` separately. It skips moving aliases, digest pins and local images. Suggestions require matching platform metadata. The UI skips discovery for 32-bit ARM images with no known variant. Both configured-tag checks and discovery treat omitted ARM64 and AMD64 variants as `v8` and `v1`, respectively. Suggestions indicate platform compatibility, not application or data compatibility.

The UI lists at most four pages and 2,000 tags per lookup. Pagination and redirects must stay on the same HTTPS repository tag list. The UI probes up to five candidates in descending version order, with a 15-second deadline per lookup, 32 lookup attempts and one minute total per scan. Scheduled scans rotate between registries and resume after the last attempted image and platform within each registry. The UI keeps that position through temporary registry failures and missing agent snapshots. Manual checks do not change this order. Incomplete discovery does not invalidate configured-tag checks.

**Cleanup > Images** shows separate suggestions for each deployed platform, even when replicas share the same image index. A **Newer tag** suggestion is advisory: review release notes and change the Compose tag yourself. Upgrade, update counts and notifications still refer to the configured tag.

Set these preferences on the UI. For example, to see only stable fixes for the current minor release:

```dotenv
IMAGE_UPDATES_ENABLED=true
IMAGE_VERSIONS_ENABLED=true
IMAGE_VERSION_SCOPE=patch
IMAGE_VERSION_PRERELEASES=false
```

`IMAGE_VERSION_SCOPE` sets the largest allowed change. From `1.2.3`, `patch` allows `1.2.4`, `minor` also allows `1.3.0`, and `major` (default) also allows `2.0.0`. `IMAGE_VERSION_PRERELEASES=true` includes `alpha`, `beta`, `rc`, `pre`, `preview` and `dev` suffixes with an optional number, such as `1.3.0-rc.1`. Other suffixes such as `-alpine` and `-slim` are excluded to avoid switching image families. A prerelease can advance to its stable release even when prerelease suggestions are disabled.

Forward the variables in Compose as shown above, then recreate the UI with `docker compose up -d --no-deps --force-recreate docklight`. Narrower preferences hide incompatible cached suggestions immediately. Run a manual image check or wait for the next scan to find new matches.

## Image update detection and notifications

Image checks are **disabled by default**. Enable them only on the coordinating UI that has one `master: true` host in `hosts.yml`. No extra container is required. The UI queries every configured agent (including the master host) through authenticated `GET /v1/image-updates`, then checks registries itself. Child agents do not schedule checks, contact registries for detection, or send notifications. Upgrade both the UI and agents; older or unreachable agents show unknown status rather than current status. Master ownership must have been verified recently and no master conflict may be present before checks or delivery start.

Ownership is verified per host. An unreachable non-master host, TLS/authentication failure, invalid identity, or failed registration pauses only that host's image checks and notifications; healthy verified hosts continue. Background verification registers the reachable master first, then registers reachable siblings independently with bounded requests. A hanging sibling registration cannot consume the entire verification deadline. Failed hosts show unknown/unavailable status and retain notification acknowledgements and pending channel retries. Reconnected hosts become eligible after successful verification; fresh image comparisons run on the next scheduled or manual check. Snapshot and cached-notification node identities must match the verified agent. A missing/unverified master, stale or interrupted verification, or a detected/remembered ownership conflict still pauses all image work. Running scans and notification delivery recheck permission before starting more work. Coordinated maintenance upgrades retain their existing strict preflight and explicit offline-skipping behavior.

The UI needs outbound connectivity to registries, SMTP and MQTT. In the local Compose example above, change the **UI** service's networks to `networks: [management, outbound]` when enabling this feature; keep the management network internal and do not publish any additional ports. The agent's outbound connection alone is not enough, because detection and delivery run in the UI.

Set these values in the Compose project's `.env` file:

```dotenv
IMAGE_UPDATES_ENABLED=true
IMAGE_UPDATES_INTERVAL=6h
```

The UI reads environment variables, not `.env` files directly. Compose uses `.env` for interpolation; the UI service's `environment` entries above explicitly pass these settings into the container. For an existing deployment, add those two entries before enabling checks. `IMAGE_UPDATES_ENABLED` defaults to `false`; `IMAGE_UPDATES_INTERVAL` defaults to `6h`. Both values are validated at startup, even when checks are disabled. Invalid booleans or intervals fail startup. Recreate the UI with `docker compose up -d --no-deps --force-recreate docklight` after changing environment values; `docker compose restart` does not refresh container environment. The earlier updates YAML file and its path override are no longer read; move any existing toggle/interval settings into these variables.

The interval accepts Go durations from `1m` to `168h`; six hours is recommended to limit registry traffic. A scan runs after startup once master ownership has been verified (normally within a minute), then on the interval. Each agent request has a 35-second client budget, each distinct registry lookup has a 20-second budget, and an entire scan has a ten-minute budget. After an HTTP 429 response, remaining images on that registry are left unknown until the next scan rather than continuing to hit the rate limit. Checks run independently of browser requests and ordinary operation locks. A large or slow fleet can exhaust the scan budget; interrupted hosts remain unknown. Failed notification deliveries are retried on the next one-minute worker tick while their results are fresh, with a one-minute delivery budget per tick. Restart the UI after changing notification files.

On the master host's **Maintenance** page, select hosts and choose **Check image updates now** to bypass the interval for those hosts. This only refreshes image metadata and registry comparisons; it does not pull, recreate, upgrade or restart containers, and does not require the upgrade confirmation checkbox. Checks must be enabled and the master must be verified, with no ownership conflict. Selected unavailable or unverified hosts are reported and skipped without blocking the others. Active management maintenance blocks submission. The background worker queues one manual check at a time behind any current scan or delivery, with the same ten-minute scan budget. The page polls progress and per-host result counts; without JavaScript, use **Refresh maintenance status**. Reopen the Containers page to see refreshed badges. Unselected hosts keep their cached results and notification history. Existing acknowledgements prevent repeat notifications; newly found updates use normal SMTP/MQTT delivery. Manual checks do not reset the scheduled scan interval. Manual progress is not persisted across UI restarts; the normal startup scan still runs. Repeated manual checks can consume registry rate limits.

The configured tag is resolved for the deployed container's OS, architecture and variant. Missing deployed variant metadata is accepted only when the registry index has one matching candidate; ambiguous platform entries remain unknown rather than selecting the first image. Nested indexes are checked at each level, up to eight levels. Comparisons use matching digest types: the remote configuration digest versus the deployed image ID on Docker's classic image store, or the remote platform-manifest digest versus the container's selected manifest on the containerd image store. Containerd's top-level image ID may identify a multi-platform index; it is never compared with a configuration digest. A change to another platform alone therefore does not mark this container outdated. Missing or ambiguous deployed manifest metadata remains unknown. The mutable local tag and container ID are never used as the deployed digest. Registry manifests and small image configuration blobs are read; image layers are never downloaded, and no pull, build, restart or upgrade is performed. Pulling a newer image without recreating its container therefore still reports an available update. A changed SHA means different content, not a guarantee of a newer or compatible application version. Optional [version suggestions](#compatible-version-suggestions) compare full versions and skip short aliases such as `1.27`.

Checks cover existing running and stopped containers, including management services. Digest-pinned references, raw image IDs, temporary update helpers and locally built images without registry provenance are explicitly marked not tracked. To exclude a container, set `io.docklight.updates: "false"` in its labels. Unused images are not monitored. HTTPS registries are required; there is no insecure-registry bypass.

For private registries, the **UI** also needs a dedicated Docker authentication configuration. Authenticate it outside Docklight using `docker --config <directory> login <registry>`, then mount that directory read-only into the UI at `/root/.docker:ro` (or set `DOCKER_CONFIG` to another mounted directory). Keep the agent's existing credentials mount for manual upgrades; the UI's mount does not replace it. Docker Desktop/external credential helpers are unavailable unless their executable is installed in the UI image; use a dedicated file-backed login configuration instead. Do not mount unrelated host credentials. Private registry CA certificates must be trusted by the UI; TLS verification is never disabled.

### Email: `smtp.yml`

Create `/data/smtp.yml` on the coordinating UI to enable email independently of MQTT:

```yaml
host: smtp.example.com
port: 587
user: sender@example.com
password: replace-with-smtp-password
from: sender@example.com
to:
  - admin@example.com
starttls: true
ssl: false
insecure_skip_verify: false
# ca_file: /data/certs/mail-ca.crt
```

These fields correspond to elprotector's `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM`, `SMTP_TO`, `SMTP_STARTTLS` and `SMTP_SSL`. Recipients are a YAML list of plain email addresses rather than a comma-separated environment value. The sender falls back to the user, then the first recipient. Port 587 and STARTTLS are defaults. For port 465 set `ssl: true` and `starttls: false`. SMTP authentication uses PLAIN over TLS; servers that require other authentication mechanisms are not supported. An unauthenticated relay is supported by omitting user/password, but TLS remains required.

Certificate verification is enabled by default. Prefer `ca_file` to trust a private CA or self-signed server certificate while retaining server identity checks. As an SMTP-only escape hatch, set `insecure_skip_verify: true` in `smtp.yml` to disable certificate-chain and hostname verification for either STARTTLS or implicit TLS. **Warning: TLS still encrypts the connection, but an attacker can impersonate the SMTP server and capture credentials or email.** Registry and MQTT TLS verification are unaffected. If `ca_file` is also configured, it must still be readable and contain a valid certificate. `SMTP_INSECURESKIPVERIFY` is not read from the environment; this setting is YAML-only. Restart the UI after changing it.

All recipients must accept the envelope before any message body is sent. Successful SMTP DATA acceptance counts as delivery; it does not prove inbox arrival. No test message is sent on startup.

### MQTT: `mqtt.yml`

Create `/data/mqtt.yml` on the coordinating UI:

```yaml
broker: ssl://mqtt.example.com:8883
user: docklight
password: replace-with-mqtt-password
topic: docklight/image-updates
# ca_file: /data/certs/mqtt-ca.crt
```

MQTT publishes non-retained JSON events using QoS 1 and requires broker acknowledgement before recording success. The broker must include an explicit port. `ssl://` uses verified TLS; `tcp://` is only appropriate on an isolated local network or encrypted VPN and exposes credentials and messages otherwise. URL credentials, wildcard topics and disabled TLS verification are not supported. The client publishes only; it does not subscribe, perform Home Assistant discovery or accept commands.

Both notification channels identify the configured host name, agent-reported Docker hostname, agent address, image/tag, platform, deployed/available SHA, detection timestamp and affected container/stack/service names. Agent tokens, registry credentials and notification passwords are never included. After a fleet scan, email combines all pending updates across hosts into one Docklight-branded digest, grouped by host, stack and service/image, with an inline logo and a plain-text alternative. No external image download is needed. Subjects summarize the batch, for example `[Docklight] 3 image updates across 2 hosts`. Counts describe distinct host/image/platform/SHA update events; an image shared by several services can appear in several detail sections. Services without Compose metadata are counted per container. MQTT remains one JSON message per event; fields are `id`, `type`, `host` (`id`, `name`, `address`, `hostname`), `image`, `platform`, `deployed_sha`, `available_sha`, `detected_at` and `targets` (each with `container`, `stack`, `service`).

Update events are grouped by host, image/tag, platform and deployed/available SHA. Replicas share an event, as do aliases of the same agent identity. Each channel tracks success independently in SQLite, surviving UI replacement. SMTP acceptance acknowledges every event included in the digest in one saved state change; a failed send leaves the whole batch pending. Already-emailed events are omitted, and no email is sent when nothing is pending. Failed notifications retry on the existing minute delivery tick; retries combine all still-pending, fresh updates into one email and may include newly detected updates. Unchanged acknowledged updates are not sent again every scan. Each channel receives half the one-minute delivery budget, so a slow SMTP send does not consume MQTT's budget. MQTT rotates pending attempts between ticks so a slow event cannot indefinitely block later ones. Rotation restarts when the UI restarts; successful acknowledgements remain durable. Delivery history is cleared only after a comparable image/platform is observed and the old update is no longer active; unrelated unknown images do not block cleanup. Empty snapshots, absent images, disabled checks and registry/agent failures do not reset successful delivery state. A possibly matching unknown or untracked replica keeps history conservative. Records for absent images remain until a comparable observation resolves them or their configured host is removed. Older delivery records recover image identity from cached results where possible; records without recoverable identity remain until their configured host is removed. Delivery stops for stale results. A crash after external acceptance but before the SQLite write, or a lost acknowledgement, can still cause duplicate delivery of the batch: exactly-once SMTP/MQTT delivery is not possible. MQTT consumers can deduplicate using the stable event `id`.

### Restart behavior

The coordinator checks images on startup after ownership verification. A scan is not itself a new update: matching deployed images stay current, unchanged acknowledged updates are not emailed again, and genuine unresolved updates retain their badges. Failed deliveries remain pending. Changes to containerd's top-level index identity do not create new events when the selected platform manifest is unchanged.

Upgrade both the UI and agents for storage-aware image metadata (`GET /v1/image-updates` response version 2). Older agents and cached results from older metadata versions remain unknown until a fresh supported snapshot arrives, rather than generating unverified update badges or notifications. The SQLite schema and stored-state version are unchanged; existing acknowledgement flags are retained. Corrected containerd digest identities may produce one new notification for a genuinely outstanding update after upgrading.

Persist the UI database (default `/data/sessions.db`, or the configured `DB_PATH`) and each agent's data directory, including `/data/maintenance.json`. The development Compose file mounts both `/data` directories. If `DB_PATH` points outside the persistent mount, recreating the UI loses delivery history. Losing an agent's maintenance state creates a new node identity; do not delete this state to fix update checks. A replacement node is treated as a different host, not silently deduplicated with the previous node.

### UI and configuration safety

Containers and referenced images show an accessible text/icon update badge with expandable SHA/check details. Containers with available updates also have an amber border. Collapsed stacks show a count of distinct affected services, not replicas; standalone groups count containers. Unknown, untracked and stale results are distinct from current status. Reconnect/page reload and existing post-operation inventory refreshes read the cached results without registry requests. A newly deployed image remains unknown until the next scheduled check; inventory rendering cannot label it from an older cached SHA.

Image checks are enabled only through `IMAGE_UPDATES_ENABLED`. The notification-file defaults can be changed with UI environment variables `SMTP_FILE` and `MQTT_FILE`. When checks are enabled, a missing SMTP or MQTT file disables only that channel, while a present but malformed notification file fails startup rather than silently disabling alerts. Unknown keys and multiple YAML documents are rejected. Notification-file values are literal; no environment interpolation occurs. Keep files containing credentials outside Git, restrict filesystem access (for example, mode `0600`), and mount them read-only when using separate mounts. The repository and build context ignore `smtp.yml` and `mqtt.yml`. No secrets need to be installed on child agents.

The UI adds an `image_updates` table. Back up the UI database before upgrading; older releases refuse the additional table, so downgrading requires restoring the backup. Losing the database loses deduplication history and may cause notifications to repeat. Schema versioning or corrupt persisted state fails startup instead of silently resetting alert history.

## Storage and recovery

- UI `/data`: `sessions.db` for maintenance and image-check/delivery state; host configuration, optional notification configuration and CA certificates.
- Agent `/data`: persisted jobs/results (latest 100 completed operations), temporary image overrides and Buildx state when `BUILDX_CONFIG=/data/buildx`.
- Original Compose files and application volumes are never edited/deleted by Docklight.

There is no Activity menu or operation-history list. After submitting an action, its result page shows progress, output and errors. Keep that URL to revisit the result. Agents retain bounded job records for result retrieval, restart recovery and management-update safety; removing the history UI does not remove these safeguards or delete existing records. Login failures and submitted-operation receipts are written to UI container logs.

The **Operation** bar shows the selected host's active or latest operation. A new submission opens its log. Switching hosts, reconnecting or returning to the dashboard shows the compact summary. Click the summary or press Enter or Space to toggle the log. Completion and failure update the status without changing your choice.

With JavaScript enabled, Docklight checks running operations every three seconds even when the log is closed. Scroll up or select **Pause output** to freeze the displayed log while status checks continue. Select **Jump to latest** to catch up, including any final errors. Pausing or collapsing the log does not stop the operation.

If an automatic status check fails, Docklight disables actions until polling recovers. If **Reconnect** fails for the same host, the previous log remains available and actions stay disabled until a successful reconnect. If the agent no longer has the job, polling stops and the bar shows **unavailable**. Use **Reconnect** to verify host state before making changes.

If you lose the response to an action, use **Reconnect** on **Containers** or **Cleanup** and check the result before retrying. Opening an older result or visiting **Maintenance** does not verify the action. Docklight never resubmits it automatically.

Temporary agent disconnects are retried without reloading or resubmitting the operation. On success or failure, container and resource lists refresh in place, with three checks spaced three seconds apart to catch delayed Docker state changes. Failed inventory requests keep the existing lists visible and show a retry/error message. If the targets change, review and confirm the new selection. Without JavaScript, reload manually to see progress or current inventory.

The history-list API (`GET /v1/jobs`) has also been removed. Update the UI and agents together: older UIs still request that endpoint. Submitting operations (`POST /v1/jobs`) and retrieving a specific result (`GET /v1/jobs/{id}`) remain supported.

The UI keeps the historical filename `/data/sessions.db` for compatibility. It ignores legacy session and output acknowledgement rows and never writes new sessions to disk. The database contains no usernames, stack configuration or notification credentials. Known schemas receive additive migrations; unknown schemas are refused. Backups are not automatic. Changing databases loses notification history and changes coordinator identity; do not replace a coordinating UI's database without reviewing its agent registrations and interrupted maintenance first.

Operations continue after a browser/UI disconnect. Agent restart marks unfinished ordinary jobs failed with an **unknown outcome** warning; it does not retry destructive operations. Update jobs reconnect to their detached helper. While a management update is unresolved, further mutations are blocked. If a helper was manually removed or an agent died before launching it, inspect Docker manually; stop the agent, back up its data, remove the affected `job-<uuid>.json`, then restart. Do not clear uncertain jobs without checking the host.

Only one agent instance may use a given data directory and Docker daemon for mutations. Docklight serializes its own actions, not commands issued by external Docker clients. Resource deletion rechecks references and uses Docker's non-force deletion as the final guard; external users can still race an operation.

## Environment

UI: `ADDR` (`:8080`), `BASE_URL` (`/`), required `ADMIN_PASSWORD`, `DB_PATH` (`/data/sessions.db`), `HOSTS_FILE` (`/data/hosts.yml`), `COOKIE_SECURE` (`false`), `FLEET_ENABLED` (`false`), `FLEET_INTERVAL` (`60s`), `HEALTH_NOTIFICATIONS_ENABLED` (`false`), `IMAGE_UPDATES_ENABLED` (`false`), `IMAGE_UPDATES_INTERVAL` (`6h`), `SMTP_FILE` (`/data/smtp.yml`), `MQTT_FILE` (`/data/mqtt.yml`), optional `DOCKER_CONFIG` for dedicated registry credentials. Login is password-only.

Agent: `ADDR` (`:8081`), required `AGENT_TOKEN`, `STACKS_ROOT` (`/stacks`), `DATA_DIR` (`/data`), optional paired `TLS_CERT`/`TLS_KEY`. Operations have a ten-minute timeout, except Build (two hours). A restart already in progress can finish after the deadline. Compose paths must be absolute and resolve within `STACKS_ROOT`; symlink escapes are rejected.

For Windows Docker Desktop development, use the development example and WSL/Linux-side Compose project paths for Compose management. Linux-style paths in Docker labels must be accessible inside the Linux agent. Arbitrary Windows-native host path translation is not supported by the identical-path model.
