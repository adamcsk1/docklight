# Development

Docklight uses Go, server-rendered HTML and plain CSS. No Node/npm build or frontend runtime dependency is required.

```sh
go test ./...
go test -race -cover ./...
go vet ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
go build ./cmd/docklight
go build ./cmd/docklight-agent
docker build --build-arg BUILD_COMMIT="$(git rev-parse HEAD)" --target ui -t docklight:dev .
docker build --build-arg BUILD_COMMIT="$(git rev-parse HEAD)" --target agent -t docklight-agent:dev .
```

Tests cover admin authentication/session expiry/throttling, CSRF/origin checks, per-host routing and token secrecy, TLS/redirect rejection, exact-image recreation, failed-pull behavior, mutation serialization, job restart recovery, protected containers and referenced-resource deletion. Health tests cover minimal unauthenticated responses, security headers, the agent's exact-route authentication bypass, Dockerfile wiring and HTTP/TLS probe behavior. Maintenance tests cover master conflicts, atomic claims, lease expiry with active helpers, replay-safe jobs, persistence failures, partial updates, retries, lost responses, service-health verification and coordinator restart. Removed feature tests are replaced with tests for the smaller API and UI; a passing suite is not proof that all operational failures are impossible.

Image-update tests use an in-process TLS registry, SMTP server and MQTT broker; they do not send real notifications. They cover deployed/config SHA comparisons, multi-platform selection, authentication failures, read-only agent snapshots, local/pinned exclusions, independent channel retries, persistent restart deduplication, stale/unknown results, master-conflict gating and cached accessible UI badges. SMTP checks exercise STARTTLS, implicit TLS, partial recipient rejection and accepted DATA with a lost QUIT response. MQTT checks exercise TLS, QoS 1 acknowledgement, rejection and cancellation. Run `go test ./internal/imageupdates ./internal/management ./cmd/docklight` for focused coverage.

Regression cases also cover failed ownership verification and registration, ownership loss during scans, rotating delivery attempts with a permanently failing channel, per-image cleanup beside unknown images, and missing/ambiguous ARM variants in flat and nested indexes. Real local TLS connections exercise bearer-token exchange, cross-host token/CDN redirects and challenges, HTTPS downgrade rejection, and credential/error isolation.

Image-update enablement and interval come from `IMAGE_UPDATES_ENABLED` and `IMAGE_UPDATES_INTERVAL` in the UI process environment. Configuration tests cover disabled defaults, overrides, malformed values, interval bounds, the master-host requirement, and unchanged SMTP/MQTT YAML validation. The application does not load `.env`; Compose forwards those settings explicitly.

SMTP `insecure_skip_verify` is a YAML-only opt-in, disabled by default. Tests cover omitted/false/true and malformed values, default rejection of untrusted certificates and hostname mismatches, and explicit opt-in delivery over both STARTTLS and implicit TLS. TLS-unavailable connections still fail, configured CA files are still validated, and MQTT YAML rejects the SMTP-only option. Registry and MQTT TLS verification are not changed by this option.

Symlink regressions cover Compose files, project directories and custom environment files, including chained escapes and valid links within the root. Linux tests fail rather than skip if symlinks are unavailable. On Windows, enable Developer Mode with administrator approval, or run the tests locally in a Linux container. Set `DOCKLIGHT_REQUIRE_SYMLINKS=1` to prohibit skips; CI enforces this explicitly.

Use a fully patched supported Go toolchain for local builds. The module and Dockerfile require Go 1.27.4; CI tracks the latest Go 1.27 patch release. With the default `GOTOOLCHAIN=auto`, Go downloads the required toolchain when necessary. Update the Dockerfile pin alongside the module minimum to avoid stale cached minor-version tags. A newer minor version with an old patch level can still contain known security flaws. CI also checks reachable Go vulnerabilities before publishing. This does not replace scanning runtime OS/Docker CLI dependencies or testing deployment security.

## Browser presentation checks

The UI retains Docklight's original dark monospace palette, resource grids, buttons and badges. Containers, cleanup and maintenance have separate screens. Containers are grouped by Compose project in native collapsible sections, collapsed by default, with running/total counts and a separate standalone group. Secondary actions use a nested disclosure; target selection stays visible so primary actions cannot conceal a whole-stack scope. Mobile controls have a minimum height of 44 pixels. Groups and containers are sorted by name. A small external script remembers stack accordion state in local storage, scoped by base URL, host and stack. If JavaScript or browser storage is disabled, the native controls still work without persistence. Navigation remains visible on mobile. The Content Security Policy permits same-origin scripts, CSS and images, but no inline code/styles or evaluation.

CI uses Playwright as an isolated test tool, not an application dependency. The browser test starts a temporary UI with a fake agent; it never calls Docker. It checks login, stack grouping/counts and keyboard collapse, host selection, protected/read-only actions, confirmation, operation output escaping and logout at 1440, 900, 390 and 320 pixel widths, both at `/` and `/docklight`, with JavaScript disabled. It also checks overflow, original design colors, section navigation and browser/CSP errors. Go tests cover session invalidation on restart, the UI database schema, persisted output acknowledgements, additive migration, and refusal to modify incompatible databases.

Keyboard regressions exercise implicit submission with JavaScript both on and off, explicit action payloads, validation focus, the Builds disclosure and resource identifiers at 320 pixels. The first submit control in a management form uses `formmethod="dialog"` outside a dialog so Enter on a checkbox sends nothing. A disabled default button is insufficient: Chrome can skip it and activate the next action. Only the deletion button validates the shared deletion checkbox. Server-side validation remains authoritative.

Additional JavaScript-enabled checks verify collapsed defaults, open/closed state restoration, host/stack isolation, standalone state and resize/reload persistence. Malformed stored values are ignored, and disabled local storage must not cause browser errors or disable native accordions. Only presentation preferences go into local storage. The UI stores sessions in memory and sends the random session token in an `HttpOnly`, `SameSite=Strict` cookie. When a session expires, asynchronous requests receive HTTP 401 with the login path in `Location`; document requests redirect to login.

Stack summaries keep names on the left and one compact segmented status strip on the right: `2/2 running`, `↑ 1 update`, and `1 unknown`. Update counts retain service/container meaning in accessible names and hover descriptions; unknown includes stale checks. At mobile widths the strip sits below the name, left-aligned, and wraps without overflow. Image-update browser checks assert compact segment height and spacing, alignment, non-overlap, long unbroken names, standalone groups and mixed status counts with and without JavaScript. They also exercise both sides of the 672px mobile breakpoint and preserve native disclosure keyboard behavior and focused image details during inventory refresh.

Email tests cover multi-host digest grouping, per-channel retries, whole-batch acknowledgement and persistence failures, restart deduplication, safe HTML escaping, MIME alternatives, inline logo bytes, ASCII transport and SMTP/TLS acceptance. The browser email fixture uses the real HTML template and logo at desktop and mobile widths; it checks layout, not rendering in Outlook, Gmail or other inbox clients. No real notifications are sent by these tests.

Image-update restart tests close and reopen the real SQLite database with a fresh application instance, reverify ownership and rescan. They cover successful and pending delivery, temporary empty inventories, completed deployments, badges and new registry content. Agent fixtures cover classic and containerd image stores, the selected manifest's actual platform, and ambiguous/missing descriptors. Registry-backed tests use verified local TLS to distinguish platform manifests from index/config digests and prove that another architecture's update does not produce false badges or notifications. Cached snapshots carry their metadata protocol version so older comparison results cannot be reused as verified observations.

Manual image-check tests cover authenticated/CSRF-protected submission, host selection, ownership loss, maintenance blocking, background worker wakeup, unavailable metadata, persistence failure, refreshed badges and SMTP/MQTT acknowledgement preservation. Subset monitor tests verify that unselected hosts are not queried and retain notification history even when their cached results expire. The manual-check browser fixture exercises the alternate form action without upgrade confirmation, native and JavaScript submissions, progress/results, preserved selection/focus, root/subpath URLs and mobile layout.

Host-isolation regressions cover partial startup, offline/TLS/authentication/identity/registration failures, a hanging sibling registration, mixed-host manual checks, restored SQLite notification history, independent SMTP/MQTT retries and replacement-agent identities. Monitor tests cover host permission loss before/after metadata fetch and registry resolution, and revalidation before each delivery channel. Master failures and detected/persisted conflicts still block all image work; existing maintenance preflight tests retain the stricter upgrade rules.

On a dashboard request without a job ID, `GET /v1/jobs/current` restores the selected agent's active job, or its newest retained completed job. The response contains no coordinator credentials or operation history. Older agents without this endpoint still support explicit job links. Operation polling uses an authenticated same-origin JSON endpoint that fetches only the selected host's job. On completion, a separate authenticated endpoint renders container/resource fragments using the same templates as the dashboard. Three sequential inventory checks, spaced three seconds apart, catch delayed Docker changes without navigating the page. Refresh pauses while an inventory form has focus, preserving edits, and retains expanded stack/action disclosures. Dashboard requests read job status before inventory to avoid rendering a completed job beside an earlier snapshot. JavaScript-disabled pages offer manual refresh instead of timed navigation.

Fleet verification runs in the background and publishes a timestamped snapshot. Dashboard, maintenance polling and inventory reads do not trigger fleet checks or wait on the coordinator mutex. Reads remain available during conflicts; mutation controls are hidden. Ordinary submissions check durable conflict/run state, then rely on the target agent's atomic ownership/reservation checks rather than waiting for unrelated hosts. Coordinated maintenance still performs full preflight verification. Its durable scheduler remains in the UI service, not the agent.

Each action form carries a UUID request identity. Updated agents persist it as the job ID and reject reuse for a different action or owner; a repeated accepted request returns the original job. This protection lasts while the job is retained (up to 100 completed jobs plus active jobs and protected maintenance jobs). Submission acceptance uses a bounded context independent of browser cancellation; execution already uses the agent's independent context. Focused regressions cover a cancelled request during Compose pull, lost responses, replay, and rediscovery after UI and agent restart. An actual agent process crash is different: ordinary interrupted jobs are marked failed with an unknown-outcome warning, not automatically rerun.

Acknowledge output persists an acknowledgement in the UI SQLite database, scoped to the configured host ID, agent URL and exact job ID. It is shared across this single-admin UI's browsers and survives navigation, new sessions and UI restarts. It does not cancel the job or polling; completion does not reopen acknowledged output. A different job remains visible. Show output explicitly inspects an acknowledged job without removing its acknowledgement; subsequent normal navigation hides it again. Acknowledgement uses an authenticated, CSRF-protected POST, with native form navigation when JavaScript is disabled and an in-place update only after persistence succeeds when enabled. A storage failure leaves the output visible. The error stays beside the acknowledgement button through job polls until a retry succeeds. The legacy `output=hidden` URL remains a temporary display preference, not an acknowledgement.

The additive `output_acknowledgements` table preserves maintenance state. Back up the UI database before upgrading: older UI binaries reject this newer schema, so rollback requires the pre-upgrade database backup. Agent upgrades are not required for acknowledgement.

Ordinary operation output appears only on Containers and Cleanup. Maintenance uses its own locally stored fleet-update progress and step output; it does not fetch inventory or ordinary jobs or render their output controls, even with a job ID in the URL. Visiting Maintenance leaves ordinary-operation acknowledgements unchanged.

Scrolling up or clearing **Follow output** freezes the displayed log, while polling retains the latest snapshot and reports status changes. Resuming catches up even after completion or a failed reconnect. Acknowledgement moves focus to **Show output** only when focus is still inside the panel being hidden. Maintenance polling updates steps in place; a full refresh restores open steps, log positions and focus by run, host and service. Browser tests check these behaviors with delayed responses and long synthetic logs. DOM checks cannot establish what a screen reader announces.

Browser document requests receive an immediate loading shell without querying an agent. Startup and async navigation (`X-Docklight-Page: 1` with `X-Docklight-Sections: 1`) return a local shell so the destination heading and active navigation appear before agent responses. Startup replaces the current history entry instead of adding one. Older cached PWA clients that omit the sections header continue receiving complete pages. Inventory and operation output then load independently through authenticated `/inventory` and `/operation-panel` requests; a slow operation response does not hide inventory, and a slow inventory response does not hide output. Action buttons remain locked until both loads succeed. A failed section remains unavailable until Reconnect; mutations are never retried automatically. Maintenance renders directly from local coordinator state without either agent request. Background full refreshes use `X-Docklight-Full: 1` to preserve maintenance disclosures and focus. Host selection, Reconnect, screen navigation and mutation forms use `fetch()` without replacing the document. Back/Forward navigation restores host/view content, and old polling timers, observers and read requests are cancelled when the screen changes. Slow, superseded host responses cannot replace the current screen. Initial pages include a no-JavaScript link (`full=1`) to the server-rendered dashboard; ordinary HTTP clients continue receiving full pages. Browser fixtures use `X-Docklight-Full: 1` to exercise native forms directly.

Mutation payloads include the explicit submitter, CSRF token and existing UUID request identity before action buttons, targets and confirmations are locked. Host navigation remains enabled during acceptance. If focus moves elsewhere, the UI offers a link to the accepted destination. Both automatic navigation and manual retries preserve that link if the dashboard or operation panel fails to load.

Submission feedback and job progress have separate live regions. If a new request is rejected, a job that was running on that host at submission still reports its result, even with output hidden. Inventory refreshes for a job that had already finished stay in its panel. A different host's progress remains visible, and job results remain available even if inventory fails to load.

Mutations are never aborted by navigation or automatically replayed. A known agent rejection carries `X-Docklight-Outcome: rejected` on the HTTP 502 response. For accepted or uncertain requests, only a successful refresh started after the response can unlock the affected host. A warning about an offline sibling does not invalidate a successful maintenance refresh. Browser checks hold requests to verify feedback, duplicate guards, payloads and focus. Inventory refreshes retain confirmation only for matching targets, including each resource in a bulk selection and each replica of a management service. Docker identifies volumes by reusable names, so both individual and bulk volume confirmations always reset on inventory replacement.

The manifest, icons and service worker support installation at `/` or a configured base path. HTTPS (or localhost) is required for service workers and browser installation support varies. The worker caches only an explicit list of public static assets and a generic offline page; authenticated HTML, inventory, logs and POST requests are never cached. Dashboard script and stylesheet URLs use the same content hash as the worker cache so an older worker cannot serve stale assets to a new page. On async navigation, clients that update both full and abbreviated commits send `X-Docklight-Build-Details: 1`. Older tabs get a reload link in the disclosure. Activation deletes only old caches for that exact scope. Updates wait for existing clients to close rather than forcing a reload during management work. Offline navigation shows a disconnected-state page; no operations are queued. `TestBrowserAsyncUIAndPWA` covers the shell, navigation/history/focus, superseded hosts, mutation safety, cache contents, offline recovery and the no-JavaScript link using fake agents, without Docker.

Session regression checks also resize and reload the same authenticated browser context, switch mobile device metrics and user agent, then restore desktop mode. The session cookie must remain unchanged. Opening `/login` with a valid session must redirect to the dashboard rather than show a login form; expired, tampered, revoked or unavailable sessions must still require authentication.

To run locally on Linux:

```sh
npm install --prefix /tmp/docklight-browser --no-save --no-package-lock playwright@1.65.1
/tmp/docklight-browser/node_modules/.bin/playwright install --with-deps chromium
NODE_PATH=/tmp/docklight-browser/node_modules DOCKLIGHT_UI_BROWSER_TEST=1 \
  go test -v ./cmd/docklight ./internal/imageupdates -run TestBrowser -count=1 -timeout=12m
```

Optionally set `PLAYWRIGHT_BROWSER_CHANNEL=chrome` to use an installed Chrome browser, and `DOCKLIGHT_UI_SCREENSHOT_DIR` to retain screenshots outside the repository. Normal Go tests and Docker builds do not require Node or Playwright.

## Isolated Docker integration tests

Never run destructive integration tests against a real host. Create a disposable nested daemon:

```sh
docker run -d --privileged --hostname docklight-isolated-test --name docklight-test-daemon \
  -e DOCKER_TLS_CERTDIR= -p 127.0.0.1:23750:2375 docker:29-dind
# Wait until this succeeds:
docker --host tcp://127.0.0.1:23750 info
DOCKLIGHT_TEST_DOCKER_HOST=tcp://127.0.0.1:23750 go test -v ./internal/management -run TestDockerIntegration -count=1
docker rm -fv docklight-test-daemon
```

The test refuses a daemon whose hostname is not `docklight-isolated-test`. It creates a Compose service and volume inside that daemon, moves a mutable image tag, checks that recreate keeps the old image, and verifies stopped-container volume protection plus volume preservation on container deletion. The nested daemon has no host Docker socket mounted.

To also exercise actual UI/agent replacement and job recovery, build the native images as `docklight:refactor` and `docklight-agent:refactor` first. Set `DOCKLIGHT_TEST_OUTER_CONTAINER=docklight-test-daemon` along with the endpoint, then run `go test -v ./internal/management -run TestDocker -count=1 -timeout=12m`. This imports those images into the disposable daemon, creates a local throwaway registry, publishes changed images and checks that both management containers are replaced successfully. The `ordinary-upgrade-ui-crash` subtest pauses that registry to hold a real Compose upgrade, kills the UI with SIGKILL, and verifies deployment completes while the UI remains stopped. It then starts the UI with its existing data, signs in again, restores the job and inventory without a job URL, and replays the original request with a fresh CSRF token without creating another job. This is a real-container HTTP test; browser recovery tests separately use fake agents. Its `image-health-checks` subtest verifies inherited health configuration and live probes, including unset, `/` and `/docklight` UI base paths, a custom UI listen port, accepted noncanonical base-path forms, and agent HTTP plus Docker socket access. CI runs both integration tests before multi-platform publishing.

## Multi-platform publishing

CI runs unit/race tests, vet, browser checks and isolated Docker integration tests on every run. The integration tests still build local, throwaway UI and agent images. Production multi-platform builds and publishing select only affected targets: `cmd/docklight/` selects UI, `cmd/docklight-agent/` selects agent, and shared code, dependencies, Docker/build configuration or unknown inputs select both. Docs and known development-only files select neither. Release tags and missing comparison history select both. Pushes compare the entire pushed range; pull requests compare their head against the merge base. Selection logic has standard-library Python tests (`python3 -m unittest discover -s scripts -p test_ci_targets.py`).

Selected images build for `linux/amd64`, `linux/arm64`, and `linux/arm/v7`, smoke-testing the binaries and the agent's Compose/Buildx plugins under emulation. Publishing is blocked if tests or any selected target fail. Docs-only changes skip production image jobs without skipping tests.

Path detection does not notice updated base images in external registries. Change the Dockerfile or push a release tag when both images need rebuilding for updated bases.

Pushes publish selected images to `ghcr.io/<owner>/docklight` and/or `ghcr.io/<owner>/docklight-agent`: `latest` on the default branch, `sha-<commit>`, and semantic version tags from `v*` Git tags. An unchanged image retains its existing tags; it does not receive a new commit tag. Release tags publish both images with matching version tags. Pull requests build/test selected targets but do not publish. Make both GHCR packages public if anonymous pulls are required.

The Dockerfile cross-compiles Go binaries on the build platform and uses multi-architecture runtime bases. ARMv7 uses `GOARM=7`. Raspberry Pi Zero 2 W/4/5 can use ARM64; original ARMv6-only Pi Zero cannot. Emulated smoke tests do not establish physical-device reliability, memory suitability or SD-card durability.

For manual builds:

```sh
docker buildx build --build-arg BUILD_COMMIT="$(git rev-parse HEAD)" --platform linux/amd64,linux/arm64,linux/arm/v7 --target ui -t <registry>/docklight:<tag> --push .
docker buildx build --build-arg BUILD_COMMIT="$(git rev-parse HEAD)" --platform linux/amd64,linux/arm64,linux/arm/v7 --target agent -t <registry>/docklight-agent:<tag> --push .
```
