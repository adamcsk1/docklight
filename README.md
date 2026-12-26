# Docklight

Small, single-admin Docker manager for a home lab. One password-protected web UI connects to a management agent on each Docker host, including the local machine.

## Scope

- Start, stop, restart and delete containers, individually or by Compose service/stack. Restart requires running containers with a finite stop timeout and no Docker auto-removal (`--rm`).
- Show containers in Compose-stack groups with running/total counts and a separate standalone group. Groups start collapsed; browser-local storage remembers each host/stack's expanded or collapsed state across reloads.
- See unhealthy containers in stack summaries and inspect Docker health, uptime, automatic restarts, exit codes and out-of-memory kills.
- Expand **Ports** to see published IPv4 and IPv6 bindings and exposed ports without a host binding.
- View a container's recent [logs](docs/docker.md#container-logs), follow or pause updates, filter lines locally and copy or download the visible text.
- Recreate Compose services using the **exact image IDs currently in use**, without pulling or building.
- Upgrade Compose services with `docker image pull` followed by `docker compose up -d` using the pulled image's identity. A failed pull prevents the up step.
- Verify deployed replicas, image IDs and Docker health. Protect the previous working image from cleanup and [roll back a service manually](docs/docker.md#manual-image-rollback).
- Delete selected unused images, volumes and networks. Referenced resources remain read-only, including references from stopped containers.
- Update Docklight and its agents through detached helpers.
- Optionally check deployed image tags from the master coordinator, show update badges, and notify by email and MQTT without pulling or deploying images.
- Discover [newer compatible tags](docs/docker.md#compatible-version-suggestions) with optional patch, minor, major and prerelease preferences.
- Enable [Fleet monitoring](docs/docker.md#fleet-monitoring) for a cross-host dashboard, incident history and optional email and MQTT health alerts.
- Connect to remote agents over verified SSH using a dedicated key or password file, without a VPN, sidecar or local forwarded port.
- Show progress and errors for the current operation, restoring it from the agent after a reload or UI restart, without an Activity menu or history list.
- Use separate container, cleanup and maintenance screens, with expandable secondary actions and touch-sized mobile controls.
- Load host data and submit actions asynchronously without full-page navigation. Install the UI as a PWA over HTTPS, with a disconnected-state fallback rather than offline management.

Standalone containers support the same diagnostics, but their management actions are limited to start, stop, restart and delete. Docklight does not edit Compose files, create stacks, provide a terminal, or monitor CPU/memory.

## Deployment

Published images:

```text
ghcr.io/adamcsk1/docklight
ghcr.io/adamcsk1/docklight-agent
```

Both images target `linux/amd64`, `linux/arm64` and `linux/arm/v7`. Raspberry Pi Zero 2 W, Pi 4 and Pi 5 are supported architectures; **64-bit Raspberry Pi OS is recommended**. The original Pi Zero/Zero W (ARMv6) is not supported. A Zero 2 W has only 512 MB RAM: prefer running just the agent there, with the UI on another machine. Architecture builds and emulated smoke tests do not replace testing on physical hardware.

See [deployment instructions](docs/docker.md) for a complete example, TLS, remote hosts, updates and storage. See [development](docs/development.md) for tests and publishing.

To manage a remote Docker host without exposing the agent port, follow the [step-by-step SSH setup guide](docs/ssh-setup.md).

## Install as an app

Open the UI over HTTPS and use your browser's **Install app** or **Add to Home Screen** option. Localhost also supports service workers for development; plain HTTP on a LAN address does not. Installation availability depends on the browser.

The PWA caches only public static assets and a generic offline page, never authenticated pages or host data. Management requires a live connection; offline actions are not queued or replayed. Updated cached assets activate after existing app tabs/windows close, without forcing a reload during an operation.

## Security

The UI requires only `ADMIN_PASSWORD` for sign-in. It generates random session and CSRF tokens at login and keeps sessions in memory for up to 24 hours. Restarting the UI signs everyone out. Login throttling remains enabled. Put the UI behind HTTPS; do not expose either component directly to the public internet.

Every agent requires its own random `AGENT_TOKEN` of at least 32 characters. Treat it as a host administrator credential: access to the Docker socket is effectively root access. Tokens stay in the UI's server-side host configuration, never in browser requests or URLs.

Remote agent connections require verified HTTPS unless explicitly configured for an isolated local network, encrypted VPN or verified SSH transport. SSH requires a private key or password file and pinned `known_hosts`; HTTP through SSH defaults to a literal loopback agent address. Other HTTP targets require explicit `allow_http` for an isolated network beyond the SSH server. TLS and SSH host-key verification cannot be disabled. An isolated local Docker network can use HTTP without publishing the agent port. A token over unencrypted public/LAN HTTP is not secure.

Deletion is deliberate: stop containers first, then explicitly confirm deletion. Container removal does not delete volumes or Compose files. Deleting an unused volume permanently destroys its data; Docker considers a volume unused even if a stopped/deleted application may need it later.
