package dock

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func fixtureMCPBackend(t *testing.T) *mcpBackend {
	t.Helper()
	m := &Manager{dataDir: t.TempDir(), state: State{Version: 1, Routes: map[string]Route{}, Overrides: map[string]Route{}}}
	m.engine = &Engine{Socket: "/fixture/docker.sock", Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/containers/json":
			fmt.Fprint(w, `[{"Id":"fixture-container","Names":["/example-web-1"],"Image":"example/web","State":"running","Labels":{"com.docker.compose.project":"example","com.docker.compose.service":"web"},"Ports":[{"PrivatePort":80,"Type":"tcp"}]}]`)
		case "/containers/fixture-container/json":
			fmt.Fprint(w, `{"State":{"Status":"running"},"NetworkSettings":{"Networks":{"example_default":{"IPAddress":"172.18.0.2"}}}}`)
		case "/containers/dock-traefik/json":
			fmt.Fprint(w, `{"State":{"Running":true}}`)
		default:
			t.Errorf("unexpected fixture request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
		return w.Result(), nil
	})}}
	return &mcpBackend{manager: func() (*Manager, error) { return m, nil }, sync: func(context.Context, *Manager) error { return nil }, command: func(_ context.Context, args []string) (string, error) { return strings.Join(args, "\n"), nil }}
}

func mcpTestClient(t *testing.T, b *mcpBackend) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := newMCPServer(b).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "dock-test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close(); serverSession.Close(); cancel() })
	return client
}
func mcpCall(t *testing.T, c *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	r, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func decodeMCP(t *testing.T, r *mcp.CallToolResult, out any) {
	t.Helper()
	if r.IsError {
		t.Fatalf("tool failed: %v", r.Content)
	}
	data, err := json.Marshal(r.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
}

func TestMCPRoutesPreserveOwnershipAndHiddenConfiguration(t *testing.T) {
	b := fixtureMCPBackend(t)
	client := mcpTestClient(t, b)
	var list mcpRoutesOutput
	decodeMCP(t, mcpCall(t, client, "dock_list_routes", map[string]any{}), &list)
	if len(list.Routes) != 1 || list.Routes[0].Route.Owner != "auto" {
		t.Fatalf("routes=%#v", list)
	}
	source := list.Routes[0]
	if !mcpCall(t, client, "dock_delete_route", map[string]any{"key": source.Key}).IsError {
		t.Fatal("source route deletion accepted")
	}
	changed := MCPRouteInput{ID: source.Route.ID, Hostname: source.Route.Hostname, Project: "example", Service: "web", Protocol: "http", Port: 8080}
	if !mcpCall(t, client, "dock_update_route", mcpUpdateInput{Key: source.Key, Route: changed}).IsError {
		t.Fatal("source destination edit accepted")
	}
	input := MCPRouteInput{ID: "manual", Hostname: "custom.example.localhost", Project: "example", Service: "web", Protocol: "http", Port: 19000}
	var result mcpMutationOutput
	decodeMCP(t, mcpCall(t, client, "dock_create_route", mcpCreateInput{Route: input}), &result)
	if !result.Saved || result.Key != "ui/manual" {
		t.Fatalf("create=%#v", result)
	}
	if !mcpCall(t, client, "dock_create_route", mcpCreateInput{Route: input}).IsError {
		t.Fatal("duplicate creation overwrote configuration")
	}
	spaced := input
	spaced.ID = " manual "
	if !mcpCall(t, client, "dock_create_route", mcpCreateInput{Route: spaced}).IsError {
		t.Fatal("normalized duplicate creation overwrote configuration")
	}
	input.Hostname = "updated.example.localhost"
	input.Protocol = "https"
	decodeMCP(t, mcpCall(t, client, "dock_update_route", mcpUpdateInput{Key: result.Key, Route: input}), &result)
	decodeMCP(t, mcpCall(t, client, "dock_set_route_enabled", mcpEnabledInput{Key: result.Key, Enabled: false}), &result)
	decodeMCP(t, mcpCall(t, client, "dock_list_routes", mcpListInput{Project: "example"}), &list)
	var saved Route
	for _, item := range list.Routes {
		if item.Key == "ui/manual" {
			saved = item.Route
		}
	}
	if saved.Enabled || saved.Hostname != input.Hostname || saved.ListenPort != 443 || !saved.TLS {
		t.Fatalf("saved route=%#v", saved)
	}
	// The route remains administratively visible even with a stopped destination.
	m, _ := b.manager()
	m.engine.Client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.URL.Path == "/containers/json" {
			fmt.Fprint(w, `[]`)
		} else {
			fmt.Fprint(w, `{"State":{"Running":false}}`)
		}
		return w.Result(), nil
	})
	decodeMCP(t, mcpCall(t, client, "dock_list_routes", mcpListInput{}), &list)
	if len(list.Routes) != 1 || list.Routes[0].Key != "ui/manual" {
		t.Fatalf("hidden config lost: %#v", list)
	}
	decodeMCP(t, mcpCall(t, client, "dock_delete_route", mcpKeyInput{Key: "ui/manual"}), &result)
	if len(m.Routes()) != 0 {
		t.Fatal("route deletion not persisted")
	}
}

func TestMCPCommandValidationAndSyncWarnings(t *testing.T) {
	b := fixtureMCPBackend(t)
	b.sync = func(context.Context, *Manager) error { return fmt.Errorf("fixture gateway unavailable") }
	c := mcpTestClient(t, b)
	input := mcpCreateInput{Route: MCPRouteInput{ID: "saved", Hostname: "saved.localhost", Container: "example-web-1", Protocol: "http", Port: 19000}}
	var result mcpMutationOutput
	decodeMCP(t, mcpCall(t, c, "dock_create_route", input), &result)
	if !result.Saved || !strings.Contains(result.Warning, "sync failed") {
		t.Fatalf("warning=%#v", result)
	}
	for _, test := range []struct {
		name string
		args any
	}{
		{"dock_manifest_init", map[string]any{"path": "relative.yml"}},
		{"dock_manifest_apply", map[string]any{"path": "/tmp/dock.yml", "force": true}},
		{"dock_daemon", map[string]any{"action": "arbitrary"}},
		{"dock_set_route_enabled", map[string]any{"key": "ui/saved", "enabled": "yes"}},
		{"dock_create_route", map[string]any{"route": map[string]any{"id": "bad", "protocol": "http", "port": 0}}},
	} {
		if !mcpCall(t, c, test.name, test.args).IsError {
			t.Errorf("invalid arguments accepted by %s", test.name)
		}
	}
	for _, action := range []string{"init", "apply", "sync", "delete"} {
		var out mcpCommandOutput
		args := map[string]any{"path": "/tmp/file with spaces.yml"}
		if action != "delete" {
			args["project"] = "example"
		}
		decodeMCP(t, mcpCall(t, c, "dock_manifest_"+action, args), &out)
		if action == "delete" {
			continue
		}
		if !strings.Contains(out.Output, "--file=/tmp/file with spaces.yml") || out.Path != "/tmp/file with spaces.yml" {
			t.Fatalf("manifest args split: %#v", out)
		}
	}
	for _, action := range []string{"install", "uninstall", "enable", "disable", "start", "stop", "status"} {
		var out mcpCommandOutput
		decodeMCP(t, mcpCall(t, c, "dock_daemon", mcpDaemonInput{Action: action}), &out)
		if out.Output != "daemon\n"+action {
			t.Fatalf("daemon mapping: %#v", out)
		}
	}
}

func TestMCPStdioHelper(t *testing.T) {
	if os.Getenv("DOCK_MCP_TEST_HELPER") != "1" {
		return
	}
	b := fixtureMCPBackend(t)
	b.command = func(_ context.Context, args []string) (string, error) {
		fmt.Fprintln(os.Stderr, "fixture diagnostic")
		return "captured administrative output: " + strings.Join(args, " "), nil
	}
	if err := newMCPServer(b).Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
func TestMCPStdioDiscoveryAndAdministrativeOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMCPStdioHelper$")
	cmd.Env = append(os.Environ(), "DOCK_MCP_TEST_HELPER=1")
	client, err := mcp.NewClient(&mcp.Implementation{Name: "stdio-test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	catalog, err := client.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Tools) != 14 {
		t.Fatalf("tools=%d", len(catalog.Tools))
	}
	for _, name := range []string{"dock_status", "dock_list_containers", "dock_list_routes", "dock_trust", "dock_stop"} {
		r := mcpCall(t, client, name, map[string]any{})
		if r.IsError || r.StructuredContent == nil {
			t.Fatalf("stdio call failed: %s %#v", name, r)
		}
	}
}
func TestMCPCommandOutputHelper(t *testing.T) {
	if os.Getenv("DOCK_COMMAND_TEST_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stdout, "administrative stdout")
	fmt.Fprintln(os.Stderr, "administrative stderr")
	os.Exit(0)
}
func TestMCPCommandCapturesChildOutput(t *testing.T) {
	t.Setenv("DOCK_COMMAND_TEST_HELPER", "1")
	output, err := mcpCommand(os.Args[0])(context.Background(), []string{"-test.run=^TestMCPCommandOutputHelper$"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "administrative stdout") || !strings.Contains(output, "administrative stderr") {
		t.Fatalf("output=%q", output)
	}
}

func TestEmbeddedFavicon(t *testing.T) {
	m := &Manager{proxyToken: "fixture-token"}
	for _, path := range []string{"/", "/favicon.svg"} {
		r := httptest.NewRequest(http.MethodGet, "https://localhost"+path, nil)
		r.Header.Set("X-Dock-Internal-Token", m.proxyToken)
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		(&API{Manager: m}).Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s status=%d", path, w.Code)
		}
		if path == "/" && !strings.Contains(w.Body.String(), "/favicon.svg") {
			t.Fatal("favicon link missing from embedded HTML")
		}
		if path == "/favicon.svg" && (!strings.Contains(w.Header().Get("Content-Type"), "image/svg+xml") || !strings.Contains(w.Body.String(), "<svg")) {
			t.Fatal("favicon not served as SVG")
		}
	}
}

func TestMCPManifestInitUsesExplicitProjectDirectory(t *testing.T) {
	b := fixtureMCPBackend(t)
	m, _ := b.manager()
	path := filepath.Join(m.dataDir, "dock.yml")
	c := mcpTestClient(t, b)
	if !mcpCall(t, c, "dock_manifest_init", mcpManifestInput{Path: path}).IsError {
		t.Fatal("ambiguous project accepted")
	}
}

// Opt-in preview helper serves the embedded production bundle without starting
// Traefik or touching the user's runtime, routes, or certificates.
func TestDashboardPreviewHelper(t *testing.T) {
	if os.Getenv("DOCK_UI_TEST_HELPER") != "1" {
		return
	}
	b := fixtureMCPBackend(t)
	m, _ := b.inventory(context.Background())
	m.containers = append(m.containers, Container{ID: "stopped", Name: "offline-project-web-1", Project: "offline-project", Service: "web", State: "exited", Image: "example/offline", Ports: []Port{}, Networks: []string{}})
	m.state.Routes["ui/hidden"] = Route{ID: "hidden", Owner: "ui", Hostname: "hidden.localhost", Container: "offline-project-web-1", Protocol: "http", Port: 80, ListenPort: 80, Enabled: true, Status: "pending"}
	handler := (&API{Manager: m}).Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Dock-Internal-Token", m.proxyToken)
		r.Header.Set("X-Forwarded-Proto", "https")
		handler.ServeHTTP(w, r)
	}))
	if err := os.WriteFile(os.Getenv("DOCK_UI_TEST_ADDR_FILE"), []byte(server.URL), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	<-ctx.Done()
	server.Close()
	os.Exit(0)
}
