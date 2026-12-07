# Dock

Dock is a Linux-first local container gateway. A Go daemon serves the React/MUI dashboard, watches one local Docker-compatible runtime and manages a Traefik container. Existing Compose files are left alone.

## Build

Requirements: Go 1.27+, Node.js 22+, npm, a Docker Engine or rootless Podman API socket, and `mkcert` for trusted HTTPS.

```sh
make link-dev
dock serve
```

Use `make build` when you only need a workspace binary at `./dock`; use `make link-global` to connect that binary to the global command for local release testing.

`make link-dev` places a per-user command link at `~/.local/bin/dock`. Ensure `~/.local/bin` is on `PATH`. In this mode each invocation builds the current Go source before running it, and the launcher keeps the directory where you called `dock` as its working directory. Run `make web` after changing the React UI so the embedded dashboard is refreshed. The dashboard and its API are available through `https://localhost`; direct requests to the internal HTTP backend are rejected. Dock auto-detects `/var/run/docker.sock` and `$XDG_RUNTIME_DIR/podman/podman.sock`; set `DOCKER_HOST=unix:///path/to/socket` to choose another local socket. It uses `$XDG_DATA_HOME/dock` or `~/.local/share/dock` for configuration, certificates and Traefik's dynamic configuration.

## Run Dock as a user service

Rootless Podman needs permission to publish Dock's ports 80 and 443. Check `sysctl net.ipv4.ip_unprivileged_port_start`; if it is greater than 80, configure the host once:

```sh
echo 'net.ipv4.ip_unprivileged_port_start=80' | sudo tee /etc/sysctl.d/90-dock-rootless.conf
sudo sysctl -p /etc/sysctl.d/90-dock-rootless.conf
```

This allows unprivileged processes to bind ports 80 and above and persists across reboots. If Traefik cannot start, `dock serve` reports the startup error and exits, removing its managed container.

Dock also sets this limit inside the Traefik container's network namespace whenever it creates the container. The host setting and the container setting are both required for rootless port binding.

Dock can run as a systemd user service. Install the unit without enabling it, then enable it when you want Dock to start at login:

```sh
dock daemon install
dock daemon enable
```

Use `dock daemon start`, `stop`, `status`, or `disable` to manage it. `dock daemon uninstall` disables and stops the service, then removes the unit. Stopping the daemon also stops its managed Traefik container; starting it recreates or starts Traefik as needed. The user service starts with the user's systemd session.

For local testing of a standalone build, run `make link-global`. It rebuilds the frontend and binary, then points the same per-user `dock` command at the workspace binary. This is a local test link, not a package installation or publication. Switch back with `make link-dev`; remove the link with `make unlink-global`. These targets refuse to replace or remove an unrelated file or link.

## Local MCP server

Run `dock mcp` from a local MCP client to access Dock through stdio. Dock uses
the official Go MCP SDK. Starting or disconnecting this process does not start
or stop the gateway. It inherits the current user's `DOCKER_HOST`, XDG paths,
and permissions. stdout carries MCP messages only; administrative command output
is captured in tool results, and process diagnostics use stderr.

For clients that accept a JSON server configuration, use the absolute path to
your built Dock executable:

```json
{
  "mcpServers": {
    "dock": {
      "command": "/absolute/path/to/dock",
      "args": ["mcp"]
    }
  }
}
```

Build the executable with `make build`. A client can optionally set
`DOCKER_HOST=unix:///run/user/1000/podman/podman.sock` in its server environment
to select a local runtime. Configure the server in your client's settings; Dock
does not change client configuration automatically.

| Tools | Behavior |
| --- | --- |
| `dock_status`, `dock_list_containers`, `dock_list_routes` | Read runtime status, running containers, and effective routes. Lists accept an optional `project`. Route results include their stable `key` and configured routes whose destinations are stopped. |
| `dock_create_route`, `dock_update_route` | Create a dashboard-owned route or update a route by `key`, using a structured `route` with `id`, destination, `protocol`, `port`, and optional hostname/listener/TLS fields. Existing IDs cannot be overwritten by create. |
| `dock_set_route_enabled`, `dock_delete_route` | Change `enabled` by `key`, or delete a dashboard-owned route. Automatic and manifest routes retain their source-owned destinations and cannot be deleted individually. |
| `dock_manifest_init`, `dock_manifest_apply`, `dock_manifest_sync`, `dock_manifest_delete` | Perform the corresponding `dock routes` command with a required absolute `path`. Init supports `force`; init/apply/sync accept `project`. Delete removes Dock's ownership set while keeping the file. |
| `dock_daemon` | Run the systemd user-service `action`: `install`, `uninstall`, `enable`, `disable`, `start`, `stop`, or `status`. |
| `dock_stop`, `dock_trust` | Run `dock stop` or `dock trust` with their existing effects and OS permission requirements. |

For manifest init/sync without `project`, Dock resolves the Compose project from
the manifest's parent directory. Supply `project` when that directory does not
identify exactly one running project. Sync replaces the selected file; init
requires `force: true` to replace one. Administrative subprocesses do not inherit
MCP stdin, so interactive privilege prompts must be handled by running the CLI
in a terminal with the required permissions.

Route changes are saved and synced just like dashboard changes. A failed sync
returns `saved: true` with a `warning`, so clients can distinguish persisted
configuration from an applied gateway change. Like CLI apply/delete, syncing
can recreate Dock's managed Traefik container. Use `dock_daemon` with
`action: "stop"` to stop a running daemon; `dock_stop` only removes Traefik.

The dashboard shows only running containers and routes with at least one running
destination. This visibility filter preserves stored routes and overrides; they
reappear when the destination starts again. MCP route listings retain those
configurations for administration. Routes with running destinations and networking
or port errors remain visible for diagnosis.

## Trusted local HTTPS

Install `mkcert`, then run:

```sh
dock trust
```

This installs mkcert's local CA in the current user's system trust store and creates the dashboard certificate for `localhost`. Dock also imports and verifies the same CA in existing Firefox profiles (including `~/.config/mozilla/firefox`, custom profiles from `profiles.ini`, Snap and Flatpak) and Chromium NSS stores (including `~/.local/share/pki/nssdb` and Chrome/Edge Flatpak stores). On Debian/Ubuntu, browser trust requires `certutil` from `libnss3-tools`. If no browser database exists, start the browser once and run `dock trust` again. Fully restart browsers after installation, including apps with an embedded browser. Browser import failures are reported as errors; system trust alone does not confirm browser trust. Dock issues the exact or wildcard certificates required by HTTPS routes and never mounts the CA private key into Traefik. HTTPS uses port 443 by default and forwards to the selected HTTP port inside the container. Every HTTPS route automatically redirects HTTP requests on port 80 to its configured HTTPS listener, including custom ports.

## Routes

Dock discovers Compose projects and standalone containers separately. Recognized HTTP ports receive host routes (`service.project.localhost` or `container.localhost`); a Compose service gets one route without an additional container-name alias. Recognized raw TCP ports, including PostgreSQL `5432` and Mailpit's SMTP/POP3 ports `1025` and `1110`, use TCP listeners. Dock leaves unrecognized ports for explicit configuration in the dashboard or `dock.yml`, where a route can belong to a project or target a standalone container. Existing `traefik.*` labels continue to be interpreted by Traefik's native Docker provider.

Generate `dock.yml` from the running Compose project in the current directory:

```sh
dock routes init
```

Dock discovers the project and service names from the runtime. Each service key contains its route array directly, with readable protocols, relative hostnames and port mappings. No route IDs or project name need to be entered. `--force` replaces an existing manifest; `--file` selects another output path.

For example, edit the generated file to enable HTTPS for `web.app`:

```yaml
version: 1
services:
  web.app:
    - hostname: app
      protocol: https
      port: 80
  mailpit:
    - hostname: mailpit
      protocol: http
      port: "8025:8025"
    - protocol: tcp
      port: "1025:1025"
  pgsql:
    - protocol: tcp
      port: "15432:5432"
```

With a project named `example`, this creates `https://app.example.localhost`, forwarding to port 80 inside the `web.app` container. Changing `protocol: http` to `protocol: https` enables TLS, certificates and automatic HTTP redirection. TLS terminates at Dock; the container port remains the application's HTTP port. There are no `tls` or redirect options in this format.

`port` accepts a container port or a quoted `"host:container"` mapping, using the same order as Compose:

| Route | Configuration | Entry port → container port |
| --- | --- | --- |
| HTTP with its default listener | `protocol: http`, `port: 8080` | 80 → 8080 |
| HTTPS with its default listener | `protocol: https`, `port: 80` | 443 → 80 |
| HTTPS on a custom entry port | `protocol: https`, `port: "8443:80"` | 8443 → 80 |
| PostgreSQL on a custom host port | `protocol: tcp`, `port: "15432:5432"` | 15432 → 5432 |
| UDP with the same host/container port | `protocol: udp`, `port: 5353` | 5353 → 5353 |

For `https`, HTTP on port 80 always redirects to the selected HTTPS port: the custom example redirects to `https://app.example.localhost:8443`. An HTTPS route reserves HTTP port 80 for that hostname, so a separate HTTP route for the same hostname on port 80 cannot coexist with it. `tcp` and `udp` use raw port forwarding without hostnames or Dock-managed TLS. In the dashboard their entry address appears as `localhost:<host-port>` with a Dynamic badge, and the next line shows the host-to-container mapping; Dynamic identifies a listener managed by Dock, not a randomly selected port. For TCP discovery, dashboard routes, and a single TCP container port in a manifest, Dock tries the requested host port and then each higher eligible port through 65535. It keeps the assigned port across syncs and restarts while available. A TCP `"host:container"` pair (even `"5432:5432"`) or a legacy explicit `listenPort` requires that exact host port. A conflict rejects the apply and reports the port and its known owner. A single UDP port uses the same number on the host. Custom listener ports must be above 1023; HTTP/HTTPS also support 80 and 443, and Dock reserves 9080 and 9180.

Hostnames in the file are relative to the automatically detected project. `hostname: app` becomes `app.example.localhost`; `"*"` becomes `*.example.localhost`, and `"*.api"` becomes `*.api.example.localhost`. An omitted or empty HTTP/HTTPS hostname maps to the project root, such as `example.localhost`. A hostname ending in `.localhost` is treated as an explicit full address. A service can contain multiple routes; use distinct hostnames or entry ports for different HTTP destinations. Add `disabled: true` to a route to disable its listener and proxy mapping; manifest-disabled routes are hidden from the dashboard.

Apply the file from the project directory:

```sh
dock routes apply
dock routes list
```

Dock discovers the running project from the Compose working-directory labels beside `dock.yml`. Use `--project` when multiple projects share that directory, or when the manifest is stored in a different directory:

```sh
dock routes apply --file ./ops/dock.yml --project example
dock routes delete --file ./dock.yml
```

Applying a manifest is atomic and idempotent. Internal IDs are derived automatically, and routes removed from the file are removed only from that manifest's ownership set. The daemon reloads CLI changes for both the dashboard and proxy configuration. Dock does not run Compose or edit its files. A configured route replaces automatic discovery for the same service and container port, including when the host port or hostname changes.

The dashboard can change the hostname, entry port and protocol of any route and enable or disable it. Protocols can be corrected to HTTP, HTTPS, TCP or UDP when automatic discovery or a manifest picked the wrong one. For automatic and manifest routes, the destination and container port follow their source. In the dashboard, HTTPS always uses entry port 443 with an automatic HTTP redirect. Only routes created in the dashboard can change destinations or be deleted. When an applied manifest file is deleted, Dock removes its cached routes during the next refresh and resumes automatic discovery for the corresponding services. Save the effective dashboard configuration for version control with:

```sh
dock routes sync
git diff -- dock.yml
git add dock.yml
git commit -m "Update Dock routes"
```

### Configuration commands

| Command | Direction | Purpose |
| --- | --- | --- |
| `dock routes init` | Compose discovery → file | Create the initial configuration from the running project's discovered routes. Refuses to replace an existing file unless `--force` is supplied. |
| `dock routes apply` | File → Dock | Load the configuration into Dock. Routes previously owned by that file are replaced by its current contents. |
| `dock routes sync` | Dashboard → file | Write the selected project's effective routes, including dashboard edits, to the configuration file. Replaces an existing file. |

All three default to `dock.yml`, support `--file` for another path and `--project` for an explicit Compose project, and use the same `version` / `services` YAML format. `init` and `sync` detect the running project from the current directory; `apply` detects it from the configuration file's directory. Generated service manifests contain one Compose project's routes. Direct container targets use the legacy `routes:` format and cannot be written by `sync`.

`sync` is one-way: it saves Dock's current configuration to the file. It includes edited hostnames, corrected protocols, entry ports and disabled routes; it does not load file edits into Dock. Use `apply` after editing the YAML or checking out a version from Git. Dashboard changes are already active, so they do not need `apply` after `sync`.

Typical workflows:

```sh
# Configure a project through YAML.
dock routes init
# Edit dock.yml.
dock routes apply

# Save subsequent dashboard edits for version control.
dock routes sync
git diff -- dock.yml

# Apply a versioned configuration on another runtime.
dock routes apply

# Select a project and a custom configuration path explicitly.
dock routes sync --file ./ops/dock.yml --project example
dock routes apply --file ./ops/dock.yml --project example
```

`dock routes list` displays current routes and their status, including routes disabled in a manifest. The MCP route listing also includes those routes. `dock routes delete --file dock.yml` removes routes managed by that file from Dock; it keeps the YAML file and allows automatic discovery to resume. This command acts on a manifest's ownership set. Individual discovered or file-managed routes can be disabled in the dashboard.

Use `dock routes help` for an overview or `dock routes init --help`, `dock routes apply --help`, and `dock routes sync --help` for command options. The former `dock routes export` command now directs users to `dock routes sync`.

Existing flat `routes:` manifests remain supported for compatibility and standalone containers. The new generated `services:` format replaces IDs and explicit project/service fields on every route. Do not mix `services:` and legacy `routes:` in the same file.

## Runtime and networking

Containers listen on internal ports in their own network namespaces. Several projects can all use the same internal port without a host collision. Docker/Compose `ports:` publishes a port directly on the host; services routed through Dock should omit those publications. Dock connects Traefik to the application's bridge network and forwards to the container IP and internal port instead. Existing published bindings belong to the runtime and cannot be removed from a running container by a gateway; changing those bindings requires recreating that container.

For example, two separate Compose projects can both run this service without competing for a host port:

```yaml
services:
  web:
    image: nginx:alpine
    # No ports: publication is needed for Dock.
```

The application still listens on port 80 inside each container. Dock discovers that internal port and exposes each project through its own `web.<project>.localhost` hostname. Port discovery uses image `EXPOSE` metadata and Compose `expose:` declarations; neither publishes a port on the host. If the image omits a port, declare it with `expose:` in Compose. Applications must bind to a container network interface (usually `0.0.0.0` or `::`), rather than only to container loopback. Keep the default bridge network isolation; `network_mode: host` shares the host network and defeats this separation.

HTTP/HTTPS routes can share one host listener because the hostname selects the destination. Ordinary TCP/UDP streams do not carry an HTTP hostname, so routes to different applications must use different host listener ports. Each discovered TCP service gets its own host listener.

Dock starts Traefik Proxy v3 on loopback ports 80, 443 and 9180 (dashboard). It publishes the selected application listeners on loopback. Traefik joins the bridge networks used by routes and honors `traefik.docker.network` when selecting an upstream. A newly needed port or network can require Traefik recreation. The dashboard reports unavailable destinations and collisions. Keep the runtime socket private: access to the Docker-compatible API is equivalent to control of that runtime.

Automatic port discovery reads Docker-compatible API metadata (`Ports` and `Config.ExposedPorts`). It does not execute commands inside containers, inspect live sockets, or depend on shell utilities in the image. HTTP, TCP and UDP ports are included in the inventory regardless of application type. Dock automatically creates routes for recognized HTTP and TCP service ports. Compose `expose:` adds a port to discovery without publishing it on the host. An explicit route in `dock.yml` can forward to any valid container port. For a port missing from runtime metadata, the dashboard warns that Dock cannot verify whether a process is listening there.

### Known application ports

Automatic routing recognizes these declared container ports:

| Application | Container ports | Route protocol |
| --- | --- | --- |
| MySQL / MariaDB | 3306 | TCP |
| MySQL X Protocol | 33060 | TCP |
| MongoDB | 27017, 27018, 27019 | TCP |
| PostgreSQL | 5432 | TCP |
| Redis / Memcached | 6379 / 11211 | TCP |
| SQL Server / Oracle / Cassandra / DB2 | 1433 / 1521 / 9042 / 50000 | TCP |
| MQTT / AMQP | 1883 / 5672 | TCP |
| Mail test servers | 1025, 1110 | TCP |
| Vite dev / preview | 5173 / 4173 | HTTP |
| Other development servers | 3000, 3001, 4200, 5000 | HTTP |
| Web servers, admin interfaces and APIs | 80, 2019, 8000, 8001, 8025, 8080, 8081, 8082, 9000, 9001, 9090 | HTTP |

References: [MySQL protocols](https://dev.mysql.com/doc/mysql-port-reference/en/mysql-port-reference-tables.html), [MongoDB ports](https://www.mongodb.com/docs/manual/reference/default-mongodb-port/), and Vite [dev](https://vite.dev/config/server-options) / [preview](https://vite.dev/config/preview-options) ports.

Classification uses the **container port**, even when Docker maps a different host port. TCP routes use `localhost:<entry-port>`; the dashboard and `dock routes list` show the assigned port. To require specific entry ports, declare them in `dock.yml`. For example:

```yaml
version: 1
services:
  mysql:
    - protocol: tcp
      port: "13306:3306"
  mongodb:
    - protocol: tcp
      port: "37017:27017"
  frontend:
    - hostname: frontend
      protocol: http
      port: "5173:5173"
```

Vite must listen on a container network interface (`--host 0.0.0.0`). Declare its port with Compose `expose:` when the image does not include it. If Vite selects a different port because its preferred port is occupied, use `--strictPort` to keep the declaration aligned or configure that port explicitly.

## Remove Dock resources

Run `dock stop` to remove Dock's Traefik container while retaining routes and certificates. To remove all Dock data as well, stop the daemon and remove `$XDG_DATA_HOME/dock` (or `~/.local/share/dock`). Run `make unlink-global` to remove the workspace command link. `mkcert -uninstall` removes mkcert's local CA from the OS trust store; only do that if no other local development tool relies on it.
