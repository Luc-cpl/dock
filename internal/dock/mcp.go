package dock

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPCommand executes a Dock CLI operation with its output captured. Child
// commands never inherit MCP stdin or stdout.
type MCPCommand func(context.Context, []string) (string, error)

type mcpBackend struct {
	manager func() (*Manager, error)
	command MCPCommand
	sync    func(context.Context, *Manager) error
	mu      sync.Mutex
}

// ServeMCP runs independently of the gateway lifecycle. Disconnecting the
// client must not stop a user-owned daemon or its Traefik container.
func ServeMCP(ctx context.Context, executable string) error {
	backend := &mcpBackend{manager: NewManager, command: mcpCommand(executable), sync: func(ctx context.Context, m *Manager) error { return m.Sync(ctx) }}
	return newMCPServer(backend).Run(ctx, &mcp.StdioTransport{})
}

func mcpCommand(executable string) MCPCommand {
	return func(ctx context.Context, args []string) (string, error) {
		cmd := exec.CommandContext(ctx, executable, args...)
		output, err := cmd.CombinedOutput()
		text := strings.TrimSpace(string(output))
		if err != nil {
			return text, fmt.Errorf("dock %s: %w: %s", strings.Join(args, " "), err, text)
		}
		return text, nil
	}
}

type mcpEmpty struct{}
type mcpListInput struct {
	Project string `json:"project,omitempty" jsonschema:"Optional Compose project filter"`
}
type mcpStatusOutput struct {
	Status  map[string]any `json:"status"`
	Warning string         `json:"warning,omitempty"`
}
type mcpContainersOutput struct {
	Containers []Container `json:"containers"`
}
type mcpRouteItem struct {
	Key   string `json:"key"`
	Route Route  `json:"route"`
}
type mcpRoutesOutput struct {
	Routes  []mcpRouteItem `json:"routes"`
	Warning string         `json:"warning,omitempty"`
}

// RouteInput deliberately excludes ownership and server-managed status fields.
type MCPRouteInput struct {
	ID         string `json:"id"`
	Hostname   string `json:"hostname,omitempty"`
	Project    string `json:"project,omitempty"`
	Service    string `json:"service,omitempty"`
	Container  string `json:"container,omitempty"`
	Protocol   string `json:"protocol" jsonschema:"http, https, tcp, or udp"`
	Port       int    `json:"port" jsonschema:"Container destination port"`
	ListenPort int    `json:"listenPort,omitempty" jsonschema:"Host listener port; HTTPS uses 443"`
	TLS        bool   `json:"tls,omitempty"`
}

func (r MCPRouteInput) route() Route {
	return Route{ID: r.ID, Hostname: r.Hostname, Project: r.Project, Service: r.Service, Container: r.Container, Protocol: r.Protocol, Port: r.Port, ListenPort: r.ListenPort, TLS: r.TLS, Enabled: true}
}

type mcpCreateInput struct {
	Route MCPRouteInput `json:"route"`
}
type mcpUpdateInput struct {
	Key   string        `json:"key"`
	Route MCPRouteInput `json:"route"`
}
type mcpKeyInput struct {
	Key string `json:"key"`
}
type mcpEnabledInput struct {
	Key     string `json:"key"`
	Enabled bool   `json:"enabled"`
}
type mcpMutationOutput struct {
	Saved   bool   `json:"saved"`
	Key     string `json:"key"`
	Warning string `json:"warning,omitempty"`
}
type mcpManifestInput struct {
	Path    string `json:"path" jsonschema:"Explicit absolute path to dock.yml"`
	Project string `json:"project,omitempty"`
	Force   bool   `json:"force,omitempty" jsonschema:"Allow init to replace an existing file"`
}
type mcpManifestPathInput struct {
	Path string `json:"path" jsonschema:"Explicit absolute path to dock.yml"`
}
type mcpDaemonInput struct {
	Action string `json:"action" jsonschema:"install, uninstall, enable, disable, start, stop, or status"`
}
type mcpCommandOutput struct {
	Completed bool   `json:"completed"`
	Output    string `json:"output"`
	Path      string `json:"path,omitempty"`
}

func addMCPTool[I, O any](s *mcp.Server, b *mcpBackend, name, description string, readOnly bool, handler func(context.Context, I) (O, error)) {
	closed := false
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, OpenWorldHint: &closed}}, func(ctx context.Context, _ *mcp.CallToolRequest, input I) (*mcp.CallToolResult, O, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		output, err := handler(ctx, input)
		return nil, output, err
	})
}

func (b *mcpBackend) inventory(ctx context.Context) (*Manager, error) {
	m, err := b.manager()
	if err != nil {
		return nil, err
	}
	if err := m.RefreshInventory(ctx); err != nil {
		return nil, err
	}
	// Reload persisted state before mutations as the CLI/dashboard do.
	m.mu.Lock()
	err = m.reloadStateLocked()
	m.mu.Unlock()
	return m, err
}
func (b *mcpBackend) mutation(ctx context.Context, m *Manager, key string) mcpMutationOutput {
	result := mcpMutationOutput{Saved: true, Key: key}
	if err := b.sync(ctx, m); err != nil {
		result.Warning = "Configuration saved, but gateway sync failed: " + err.Error()
	}
	return result
}
func (b *mcpBackend) run(ctx context.Context, args []string, path string) (mcpCommandOutput, error) {
	output, err := b.command(ctx, args)
	return mcpCommandOutput{Completed: err == nil, Output: output, Path: path}, err
}
func explicitManifestPath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("manifest path must be an explicit absolute path")
	}
	return nil
}

func newMCPServer(b *mcpBackend) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "dock", Version: "0.1.0"}, &mcp.ServerOptions{Instructions: "Manage the local Dock gateway as the current OS user. Container lists contain running containers only. Route lists also include configured routes hidden from the dashboard because their destinations are stopped. Route keys and ownership come from dock_list_routes. File operations require absolute paths. Administrative tools have the same effects as the Dock CLI."})
	addMCPTool(s, b, "dock_status", "Read local runtime and gateway status.", true, func(ctx context.Context, _ mcpEmpty) (mcpStatusOutput, error) {
		m, err := b.manager()
		if err != nil {
			return mcpStatusOutput{}, err
		}
		result := mcpStatusOutput{}
		if err := m.RefreshInventory(ctx); err != nil {
			result.Warning = err.Error()
		}
		result.Status = m.Status()
		if result.Warning != "" {
			result.Status["ok"] = false
			result.Status["error"] = result.Warning
		}
		return result, nil
	})
	addMCPTool(s, b, "dock_list_containers", "List running containers and discovered ports, optionally by project.", true, func(ctx context.Context, in mcpListInput) (mcpContainersOutput, error) {
		m, err := b.inventory(ctx)
		if err != nil {
			return mcpContainersOutput{}, err
		}
		out := mcpContainersOutput{Containers: []Container{}}
		for _, c := range m.Containers() {
			if in.Project == "" || c.Project == in.Project {
				out.Containers = append(out.Containers, c)
			}
		}
		return out, nil
	})
	addMCPTool(s, b, "dock_list_routes", "List effective routes and their keys, including routes with stopped or missing destinations.", true, func(ctx context.Context, in mcpListInput) (mcpRoutesOutput, error) {
		m, err := b.manager()
		if err != nil {
			return mcpRoutesOutput{}, err
		}
		out := mcpRoutesOutput{Routes: []mcpRouteItem{}}
		if err := m.RefreshInventory(ctx); err != nil {
			out.Warning = err.Error()
		}
		for _, r := range m.Routes() {
			if in.Project == "" || r.Project == in.Project {
				if _, _, found := m.resolve(r, m.Containers()); !found && r.Enabled && out.Warning == "" {
					r.Status, r.Message = "pending", "Destination not found in the runtime"
				}
				out.Routes = append(out.Routes, mcpRouteItem{routeKey(r.Owner, r.ID), r})
			}
		}
		return out, nil
	})
	addMCPTool(s, b, "dock_create_route", "Create a dashboard-owned route; validate destinations, ports, and conflicts, then sync the gateway.", false, func(ctx context.Context, in mcpCreateInput) (mcpMutationOutput, error) {
		m, err := b.inventory(ctx)
		if err != nil {
			return mcpMutationOutput{}, err
		}
		r := in.Route.route()
		if err := r.Normalize("ui"); err != nil {
			return mcpMutationOutput{}, err
		}
		key := routeKey("ui", r.ID)
		for _, existing := range m.Routes() {
			if routeKey(existing.Owner, existing.ID) == key {
				return mcpMutationOutput{}, fmt.Errorf("route already exists; use dock_update_route")
			}
		}
		if err := m.SaveRoute(r, "ui", ""); err != nil {
			return mcpMutationOutput{}, err
		}
		return b.mutation(ctx, m, key), nil
	})
	addMCPTool(s, b, "dock_update_route", "Update a route by key. Automatic and manifest routes retain their source-owned destination and container port.", false, func(ctx context.Context, in mcpUpdateInput) (mcpMutationOutput, error) {
		m, err := b.inventory(ctx)
		if err != nil {
			return mcpMutationOutput{}, err
		}
		if err := m.UpdatePanelRoute(in.Key, in.Route.route()); err != nil {
			return mcpMutationOutput{}, err
		}
		return b.mutation(ctx, m, in.Key), nil
	})
	addMCPTool(s, b, "dock_set_route_enabled", "Enable or disable an existing route by key.", false, func(ctx context.Context, in mcpEnabledInput) (mcpMutationOutput, error) {
		m, err := b.inventory(ctx)
		if err != nil {
			return mcpMutationOutput{}, err
		}
		if err := m.SetEnabled(in.Key, in.Enabled); err != nil {
			return mcpMutationOutput{}, err
		}
		return b.mutation(ctx, m, in.Key), nil
	})
	addMCPTool(s, b, "dock_delete_route", "Delete a dashboard-owned route by key. Source-owned routes must be disabled or changed in their manifest.", false, func(ctx context.Context, in mcpKeyInput) (mcpMutationOutput, error) {
		m, err := b.inventory(ctx)
		if err != nil {
			return mcpMutationOutput{}, err
		}
		if err := m.DeleteRoute(in.Key); err != nil {
			return mcpMutationOutput{}, err
		}
		return b.mutation(ctx, m, in.Key), nil
	})
	for _, action := range []string{"init", "apply", "sync"} {
		description := map[string]string{"init": "Create a manifest from discovery. Existing files require force=true.", "apply": "Apply a manifest to Dock, replacing routes owned by that file and syncing the gateway.", "sync": "Write effective project routes to a manifest, replacing its contents."}[action]
		addMCPTool(s, b, "dock_manifest_"+action, description, false, func(ctx context.Context, in mcpManifestInput) (mcpCommandOutput, error) {
			if err := explicitManifestPath(in.Path); err != nil {
				return mcpCommandOutput{}, err
			}
			if in.Force && action != "init" {
				return mcpCommandOutput{}, fmt.Errorf("force is supported only for manifest init")
			}
			args := []string{"routes", action, "--file=" + in.Path}
			if in.Project != "" {
				args = append(args, "--project="+in.Project)
			}
			if in.Force {
				args = append(args, "--force")
			}
			// init/sync select projects relative to the explicit manifest path, not
			// the MCP client's unspecified working directory.
			if in.Project == "" && action != "apply" {
				m, err := b.inventory(ctx)
				if err != nil {
					return mcpCommandOutput{}, err
				}
				projects, err := m.FindProject(filepath.Dir(in.Path))
				if err != nil {
					return mcpCommandOutput{}, err
				}
				if len(projects) != 1 {
					return mcpCommandOutput{}, fmt.Errorf("provide project: expected one running Compose project for %s", filepath.Dir(in.Path))
				}
				args = append(args, "--project="+projects[0])
			}
			return b.run(ctx, args, in.Path)
		})
	}
	addMCPTool(s, b, "dock_manifest_delete", "Remove routes owned by a manifest from Dock, keeping the source file, then sync.", false, func(ctx context.Context, in mcpManifestPathInput) (mcpCommandOutput, error) {
		if err := explicitManifestPath(in.Path); err != nil {
			return mcpCommandOutput{}, err
		}
		return b.run(ctx, []string{"routes", "delete", "--file=" + in.Path}, in.Path)
	})
	addMCPTool(s, b, "dock_daemon", "Manage the Dock systemd user service. Install writes its unit; enable starts it; uninstall disables and stops it.", false, func(ctx context.Context, in mcpDaemonInput) (mcpCommandOutput, error) {
		switch in.Action {
		case "install", "uninstall", "enable", "disable", "start", "stop", "status":
		default:
			return mcpCommandOutput{}, fmt.Errorf("invalid daemon action")
		}
		return b.run(ctx, []string{"daemon", in.Action}, "")
	})
	addMCPTool(s, b, "dock_stop", "Remove Dock's managed Traefik container while retaining routes and certificates. A running daemon may recreate it; use dock_daemon stop to stop the daemon.", false, func(ctx context.Context, _ mcpEmpty) (mcpCommandOutput, error) {
		return b.run(ctx, []string{"stop"}, "")
	})
	addMCPTool(s, b, "dock_trust", "Install and verify local CA trust using mkcert and existing browser stores, and create the localhost certificate. Requires the same OS permissions as dock trust.", false, func(ctx context.Context, _ mcpEmpty) (mcpCommandOutput, error) {
		return b.run(ctx, []string{"trust"}, "")
	})
	return s
}
