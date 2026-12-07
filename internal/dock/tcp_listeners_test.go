package dock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

func freeTestTCP(int) (string, error) { return "", nil }

func TestTCPDiscoveryIsStableAcrossInventoryChanges(t *testing.T) {
	db := func(project, name string) Container {
		return Container{Name: name, Project: project, Service: "db", State: "running", Address: "172.18.0.2", Ports: []Port{{5432, "tcp"}}}
	}
	m := &Manager{dataDir: t.TempDir(), probeTCP: freeTestTCP, state: State{Routes: map[string]Route{}}, containers: []Container{db("first", "db-1"), db("first", "db-2")}}
	syncPlan := func() {
		t.Helper()
		if err := m.commitRoutesLocked(m.state); err != nil {
			t.Fatal(err)
		}
	}
	syncPlan()
	first := m.Routes()
	if len(first) != 1 || first[0].ListenPort != 5432 {
		t.Fatalf("replicas: %+v", first)
	}
	m.containers = append(m.containers, db("second", "db-3"))
	syncPlan()
	for _, r := range m.Routes() {
		if r.Project == "second" && (r.ListenPort != 5433 || r.ID == first[0].ID) {
			t.Fatalf("second service: %+v", r)
		}
	}
	dynamic, ports, _, err := m.buildDynamicLocked()
	if err != nil || !reflect.DeepEqual(ports, []Port{{5432, "tcp"}, {5433, "tcp"}}) {
		t.Fatalf("listeners: %v %v", ports, err)
	}
	services := dynamic["tcp"].(map[string]any)["services"].(map[string]any)
	if len(services) != 2 || strings.Contains(fmt.Sprint(services), ":5433") {
		t.Fatalf("wrong upstreams: %v", services)
	}
	m = &Manager{dataDir: m.dataDir, probeTCP: freeTestTCP, containers: []Container{db("second", "recreated")}}
	if err := m.reloadStateLocked(); err != nil {
		t.Fatal(err)
	}
	syncPlan()
	got := m.Routes()
	if len(got) != 1 || got[0].ListenPort != 5433 || got[0].Port != 5432 {
		t.Fatalf("lost assignment: %+v", got)
	}
	exported, err := m.ExportRoutes("second")
	if err != nil || exported.Services["db"][0].Port != "5432" {
		t.Fatalf("export pinned a dynamic port: %v, %v", exported, err)
	}
}

func TestManifestTCPConflictsAreAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dock.yml")
	if err := os.WriteFile(path, []byte("version: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := &Manager{dataDir: t.TempDir(), state: State{Routes: map[string]Route{}}, containers: []Container{{Name: "other-project", PublishedTCP: []int{15432, 15433}}}, probeTCP: freeTestTCP}
	original := Manifest{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "15432"}}}}
	if err := m.ApplyManifest(path, "alpha", original); err != nil {
		t.Fatal(err)
	}
	if got := m.Routes()[0]; got.ListenPort != 15434 || got.Port != 15432 {
		t.Fatal(got)
	}
	projected, err := m.ExportRoutes("alpha")
	if err != nil || projected.Services["db"][0].Port != "15432" {
		t.Fatalf("export: %v, %v", projected, err)
	}
	saved := func() string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(m.dataDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := saved()
	for _, manifest := range []Manifest{
		{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "15432:15432"}}}},
		{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "15432:5432"}}}},
		{Version: 1, Routes: []Route{{ID: "legacy", Protocol: "tcp", Container: "db", Port: 5432, ListenPort: 15432}}},
	} {
		err := m.ApplyManifest(path, "alpha", manifest)
		if err == nil || !strings.Contains(err.Error(), "15432") || !strings.Contains(err.Error(), "other-project") || saved() != before {
			t.Fatalf("non-atomic apply: %v", err)
		}
	}
	// An established Dock listener also has an owner, even though the proxy itself is reusable.
	secondPath := filepath.Join(t.TempDir(), "dock.yml")
	err = m.ApplyManifest(secondPath, "beta", Manifest{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "15434:5432"}}}})
	if err == nil || !strings.Contains(err.Error(), path) || saved() != before {
		t.Fatalf("displaced existing route: %v", err)
	}
	m.containers = nil
	original.Services["db"][0].Port = "15432:15432"
	if err := m.ApplyManifest(path, "alpha", original); err != nil {
		t.Fatal(err)
	}
	projected, err = m.ExportRoutes("alpha")
	if err != nil || projected.Services["db"][0].Port != "15432:15432" {
		t.Fatalf("fixed port lost: %v %v", projected, err)
	}
}

func TestTCPClaimsRespectTransportReservationsAndExhaustion(t *testing.T) {
	m := &Manager{dataDir: t.TempDir(), state: State{Routes: map[string]Route{}}, probeTCP: func(port int) (string, error) {
		if port == 9081 || port == 65535 {
			return "host process", nil
		}
		return "", nil
	}}
	save := func(id, proto string, port int) error {
		r := Route{ID: id, Container: id, Port: 9000, ListenPort: port, Protocol: proto}
		if proto == "http" {
			r.Hostname = id + ".localhost"
		}
		return m.SaveRoute(r, "ui", "")
	}
	for _, spec := range []struct {
		id, proto string
		port      int
	}{{"web", "http", 9082}, {"dns", "udp", 9083}, {"db", "tcp", 9080}} {
		if err := save(spec.id, spec.proto, spec.port); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.state.TCPListeners["ui/db"].Port; got != 9083 {
		t.Fatal(got)
	}
	if err := save("last", "tcp", 65535); err == nil || !strings.Contains(err.Error(), "65535") {
		t.Fatal(err)
	}
	if _, ok := m.state.Routes["ui/last"]; ok {
		t.Fatal("exhausted route saved")
	}
	for _, enabled := range []bool{false, true} {
		if err := m.SetEnabled("ui/db", enabled); err != nil {
			t.Fatal(err)
		}
	}
	if got := m.state.TCPListeners["ui/db"].Port; got != 9083 {
		t.Fatal(got)
	}
	if err := m.UpdatePanelRoute("ui/db", Route{ID: "db", Protocol: "tcp", Container: "db", Port: 9000, ListenPort: 9180}); err != nil {
		t.Fatal(err)
	}
	if got := m.state.TCPListeners["ui/db"].Port; got != 9181 {
		t.Fatal(got)
	}
}

func TestTCPHostListenerAndManagedProxy(t *testing.T) {
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	m := &Manager{dataDir: t.TempDir(), state: State{Routes: map[string]Route{}}}
	r := Route{ID: "db", Protocol: "tcp", Container: "db", Port: 5432, ListenPort: port}
	if err := m.SaveRoute(r, "ui", ""); err != nil {
		t.Fatal(err)
	}
	if got := m.state.TCPListeners["ui/db"].Port; got <= port {
		t.Fatalf("selected occupied host port %d", got)
	}
	// The inventory below represents the same live socket now owned by Dock.
	m.containers = []Container{{Name: "dock-traefik", PublishedTCP: []int{port}, Labels: map[string]string{"org.opencontainers.image.title": "Dock managed Traefik"}}}
	path := filepath.Join(t.TempDir(), "dock.yml")
	if err := m.ApplyManifest(path, "alpha", Manifest{Version: 1, Services: map[string][]ServiceRoute{"other": {{Protocol: "tcp", Port: fmt.Sprintf("%d:5432", port)}}}}); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentTCPRouteSaves(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m := &Manager{dataDir: dir, state: State{Routes: map[string]Route{}}, probeTCP: freeTestTCP}
			name := "db" + strconv.Itoa(i)
			if err := m.SaveRoute(Route{ID: name, Container: name, Protocol: "tcp", Port: 5432, ListenPort: 5432}, "ui", ""); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	m := &Manager{dataDir: dir}
	var ports []int
	for _, r := range m.Routes() {
		ports = append(ports, r.ListenPort)
	}
	slices.Sort(ports)
	if !slices.Equal(ports, []int{5432, 5433, 5434, 5435, 5436, 5437}) {
		t.Fatal(ports)
	}
}

func TestApplyRollsBackLateDockerBindFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dock.yml")
	if err := os.WriteFile(path, []byte("version: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := &Manager{dataDir: dir, state: State{Routes: map[string]Route{}}, probeTCP: freeTestTCP}
	if err := m.ApplyManifest(path, "alpha", Manifest{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "15432:5432"}}}}); err != nil {
		t.Fatal(err)
	}
	var actions []string
	m.engine = &Engine{Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/containers/json":
			fmt.Fprint(w, "[]")
		case "/containers/dock-traefik/json":
			fmt.Fprint(w, `{"Id":"old","State":{"Running":true},"Config":{"Labels":{"org.opencontainers.image.title":"Dock managed Traefik"}}}`)
		case "/images/create":
			fmt.Fprint(w, "{}")
		case "/containers/create":
			fmt.Fprint(w, `{"Id":"new"}`)
		default:
			actions = append(actions, r.Method+" "+r.URL.RequestURI())
			if r.URL.Path == "/containers/new/start" {
				http.Error(w, "port 25432 is already allocated", 500)
			} else {
				w.WriteHeader(204)
			}
		}
		return w.Result(), nil
	})}}
	err := m.ApplyManifestAndSync(context.Background(), path, "alpha", Manifest{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "25432:5432"}}}})
	if err == nil || !strings.Contains(err.Error(), "25432") {
		t.Fatal(err)
	}
	if got := m.Routes(); len(got) != 1 || got[0].ListenPort != 15432 {
		t.Fatalf("replaced valid manifest: %v", got)
	}
	want := []string{"POST /containers/old/rename?name=dock-traefik-previous-old", "POST /containers/new/rename?name=dock-traefik", "POST /containers/old/stop?t=5", "POST /containers/new/start", "DELETE /containers/new?force=true&v=true", "POST /containers/old/rename?name=dock-traefik", "POST /containers/old/start"}
	if !slices.Equal(actions, want) {
		t.Fatalf("gateway recovery: %v", actions)
	}
	if _, err := os.Stat(filepath.Join(dir, "traefik-signature.json")); !os.IsNotExist(err) {
		t.Fatal("failed signature committed")
	}
	if _, err := os.Stat(filepath.Join(dir, "dynamic", "routes.yml")); !os.IsNotExist(err) {
		t.Fatal("failed dynamic configuration published")
	}
}

func TestLegacySnapshotRecoversManifestListenerIntent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dock.yml")
	manifest := Manifest{Version: 1, Services: map[string][]ServiceRoute{"a": {{Protocol: "tcp", Port: "5432"}}, "b": {{Protocol: "tcp", Port: "6432:6432"}}}}
	data, err := yaml.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	routes, err := manifest.expandRoutes("alpha")
	if err != nil {
		t.Fatal(err)
	}
	old := State{Version: 1, Routes: map[string]Route{}}
	for _, r := range routes {
		r.Owner, r.Enabled, r.ImplicitTCP = path, true, false
		old.Routes[routeKey(path, r.ID)] = r
	}
	if err := atomicJSON(filepath.Join(dir, "state.json"), old); err != nil {
		t.Fatal(err)
	}
	m := &Manager{dataDir: dir, containers: []Container{{Name: "other", PublishedTCP: []int{5432, 6432}}}, probeTCP: freeTestTCP}
	if err := m.reloadStateLocked(); err != nil {
		t.Fatal(err)
	}
	m.state.TCPListeners, err = m.planTCPListenersLocked(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range m.effectiveRoutesLocked() {
		if r.Service == "a" && r.ListenPort != 5433 || r.Service == "b" && (r.Status != "conflict" || !strings.Contains(r.Message, "other")) {
			t.Fatal(r)
		}
	}
	_, ports, _, err := m.buildDynamicLocked()
	if err != nil || !slices.Equal(ports, []Port{{5433, "tcp"}}) {
		t.Fatalf("port conflict reached Docker: %v %v", ports, err)
	}
}

// Run the manifest and daemon entry points against the Docker API, including
// a port published by another project after the initial probe succeeds.
func TestFlexibleManifestRetriesLatePublicationAndReusesGateway(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dock.yml")
	if err := os.WriteFile(path, []byte("version: 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	creates, starts := 0, 0
	running, taken := false, false
	m := &Manager{dataDir: dir, state: State{Version: 2, Routes: map[string]Route{}}, probeTCP: freeTestTCP}
	m.engine = &Engine{Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/containers/json":
			io.WriteString(w, `[{"Id":"db","Names":["/alpha-db"],"State":"running","Labels":{"com.docker.compose.project":"alpha","com.docker.compose.service":"db"},"Ports":[{"PrivatePort":5432,"Type":"tcp"}]}`)
			if taken {
				io.WriteString(w, `,{"Id":"other","Names":["/other-db"],"State":"running","Ports":[{"IP":"0.0.0.0","PublicPort":5432,"PrivatePort":1234,"Type":"tcp"},{"IP":"127.0.0.1","PublicPort":5433,"PrivatePort":1234,"Type":"udp"},{"IP":"192.0.2.1","PublicPort":5433,"PrivatePort":1234,"Type":"tcp"}]}`)
			}
			if running {
				io.WriteString(w, `,{"Id":"proxy","Names":["/dock-traefik"],"State":"running","Labels":{"traefik.enable":"false","org.opencontainers.image.title":"Dock managed Traefik"},"Ports":[{"IP":"127.0.0.1","PublicPort":5433,"PrivatePort":5433,"Type":"tcp"}]}`)
			}
			fmt.Fprint(w, "]")
		case "/containers/db/json":
			io.WriteString(w, `{"NetworkSettings":{"Networks":{"alpha":{"IPAddress":"172.18.0.2"}}}}`)
		case "/containers/other/json":
			io.WriteString(w, `{}`)
		case "/containers/dock-traefik/json":
			if !running {
				http.NotFound(w, r)
			} else {
				io.WriteString(w, `{"Id":"proxy","Config":{"Labels":{"org.opencontainers.image.title":"Dock managed Traefik"}},"State":{"Running":true}}`)
			}
		case "/containers/proxy/json":
			io.WriteString(w, `{"NetworkSettings":{"Networks":{"alpha":{}}}}`)
		case "/images/create":
			fmt.Fprint(w, "{}")
		case "/containers/create":
			creates++
			var body struct{ HostConfig hostConfig }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			want := strconv.Itoa(5431 + creates)
			bindings := body.HostConfig.PortBindings[want+"/tcp"]
			if len(bindings) != 1 || bindings[0].HostPort != want || len(body.HostConfig.PortBindings) != 4 {
				t.Fatalf("unexpected bindings for attempt %d: %v", creates, body.HostConfig.PortBindings)
			}
			fmt.Fprint(w, `{"Id":"proxy"}`)
		case "/containers/proxy/start":
			starts++
			if !taken {
				taken = true
				http.Error(w, "port already allocated", 500)
			} else {
				running = true
				w.WriteHeader(204)
			}
		case "/containers/proxy":
			if r.Method != http.MethodDelete || running {
				t.Fatal("removed a running gateway")
			}
			w.WriteHeader(204)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		return w.Result(), nil
	})}}
	manifest := Manifest{Version: 1, Services: map[string][]ServiceRoute{"db": {{Protocol: "tcp", Port: "5432"}}}}
	if err := m.ApplyManifestAndSync(context.Background(), path, "alpha", manifest); err != nil {
		t.Fatal(err)
	}
	m.probeTCP = func(port int) (string, error) { t.Fatalf("re-probed a published port: %d", port); return "", nil }
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if creates != 2 || starts != 2 {
		t.Fatalf("unexpected gateway recreations: creates=%d starts=%d", creates, starts)
	}
	routes := m.Routes()
	if len(routes) != 1 || routes[0].ListenPort != 5433 || routes[0].Port != 5432 || routes[0].Status != "active" {
		t.Fatalf("effective route: %v", routes)
	}
	config, err := os.ReadFile(filepath.Join(dir, "dynamic", "routes.yml"))
	if err != nil || !strings.Contains(string(config), "172.18.0.2:5432") || !strings.Contains(string(config), "app5433") {
		t.Fatalf("published config: %s, %v", config, err)
	}
}

func TestReturningServiceDoesNotDisplaceActiveListener(t *testing.T) {
	m := &Manager{probeTCP: freeTestTCP}
	db := func(name string) Container {
		return Container{Name: name, State: "running", Address: "172.18.0.2", Ports: []Port{{5432, "tcp"}}}
	}
	sync := func(names ...string) map[string]int {
		m.containers = nil
		for _, name := range names {
			m.containers = append(m.containers, db(name))
		}
		var err error
		m.state.TCPListeners, err = m.planTCPListenersLocked(false)
		if err != nil {
			t.Fatal(err)
		}
		result := map[string]int{}
		for _, r := range m.effectiveRoutesLocked() {
			result[r.Container] = r.ListenPort
		}
		return result
	}
	for _, order := range [][]string{{"first", "second"}, {"second", "first"}} {
		m.state = State{}
		a, b := order[0], order[1]
		sync(a)
		sync()
		sync(b)
		got := sync(a, b)
		if got[a] != 5433 || got[b] != 5432 {
			t.Fatalf("revived %s displaced %s: %v", a, b, got)
		}
	}
}
