package dock

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Store the requested port with the assignment so a deliberate edit starts a new search.
type tcpListener struct {
	Requested int    `json:"requested"`
	Port      int    `json:"port"`
	Error     string `json:"error,omitempty"`
	Dormant   bool   `json:"dormant,omitempty"`
}

func probeLocalTCP(port int) (string, error) {
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if errors.Is(err, syscall.EADDRINUSE) {
		return "a host listener", nil
	}
	if err != nil {
		return "", err
	}
	return "", l.Close()
}

func (m *Manager) planTCPListenersLocked(strict bool) (map[string]tcpListener, error) {
	busy := map[int]string{9080: "Dock dashboard", 9180: "Dock gateway"}
	managed := map[int]bool{}
	for _, c := range m.containers {
		for _, port := range c.PublishedTCP {
			if c.Name == "dock-traefik" && c.Labels[titleLabel] == gatewayTitle {
				managed[port] = true
			} else {
				busy[port] = "container " + c.Name
			}
		}
	}
	var tcp []Route
	for _, r := range m.requestedRoutesLocked() {
		if r.Disabled || !r.Enabled {
			continue
		}
		if r.Protocol == "http" {
			busy[r.ListenPort] = "HTTP route " + routeKey(r.Owner, r.ID)
		}
		if r.Protocol == "tcp" {
			tcp = append(tcp, r)
		}
	}
	sort.Slice(tcp, func(i, j int) bool { return routeKey(tcp[i].Owner, tcp[i].ID) < routeKey(tcp[j].Owner, tcp[j].ID) })
	assigned := map[string]tcpListener{}
	probe := m.probeTCP
	if probe == nil {
		probe = probeLocalTCP
	}
	claim := func(r Route, port int) (string, error) {
		if owner := busy[port]; owner != "" {
			return owner, nil
		}
		if !managed[port] {
			owner, err := probe(port)
			if err != nil {
				return "", fmt.Errorf("check TCP port %d for route %s: %w", port, r.ID, err)
			}
			if owner != "" {
				busy[port] = owner
				return owner, nil
			}
		}
		key := routeKey(r.Owner, r.ID)
		assigned[key] = tcpListener{Requested: r.ListenPort, Port: port}
		busy[port] = "route " + key
		return "", nil
	}
	// Keep existing addresses first, including when a new fixed route requests one.
	for _, r := range tcp {
		old, ok := m.state.TCPListeners[routeKey(r.Owner, r.ID)]
		if ok && !old.Dormant && old.Requested == r.ListenPort && old.Port >= max(1024, r.ListenPort) && old.Port <= 65535 && (!fixedTCP(r) || old.Port == r.ListenPort) {
			if _, err := claim(r, old.Port); err != nil {
				return nil, err
			}
		}
	}
	// Reserve explicit manifest listeners before assigning new flexible routes in the same batch.
	for _, r := range tcp {
		key := routeKey(r.Owner, r.ID)
		if !fixedTCP(r) || assigned[key].Port != 0 {
			continue
		}
		owner, err := claim(r, r.ListenPort)
		if err != nil {
			return nil, err
		}
		if owner != "" {
			err := fmt.Errorf("TCP port %d requested by %s is already used by %s", r.ListenPort, key, owner)
			if strict {
				return nil, err
			}
			assigned[key] = tcpListener{Requested: r.ListenPort, Error: err.Error()}
		}
	}
	for _, r := range tcp {
		key := routeKey(r.Owner, r.ID)
		old := m.state.TCPListeners[key]
		if old.Dormant && old.Requested == r.ListenPort && !fixedTCP(r) {
			if _, err := claim(r, old.Port); err != nil {
				return nil, err
			}
		}
	}
	for _, r := range tcp {
		key := routeKey(r.Owner, r.ID)
		if _, ok := assigned[key]; ok {
			continue
		}
		for p := max(1024, r.ListenPort); p <= 65535; p++ {
			owner, err := claim(r, p)
			if err != nil {
				return nil, err
			}
			if owner == "" {
				break
			}
		}
		if assigned[key].Port == 0 {
			err := fmt.Errorf("no free TCP port from %d to 65535 for route %s", r.ListenPort, key)
			if strict {
				return nil, err
			}
			assigned[key] = tcpListener{Requested: r.ListenPort, Error: err.Error()}
		}
	}
	// A stopped automatic destination does not reserve a port. Retain its
	// preference so restarting a container can recover the same address.
	for key, old := range m.state.TCPListeners {
		if _, ok := assigned[key]; !ok && strings.HasPrefix(key, "auto/") && old.Port != 0 {
			old.Dormant = true
			assigned[key] = old
		}
	}
	return assigned, nil
}

func fixedTCP(r Route) bool {
	return filepath.IsAbs(r.Owner) && !r.ImplicitTCP
}

// Before the first sync after an upgrade, Docker may already be publishing
// listeners from the old Dock version, which did not persist assignments.
func (m *Manager) seedPublishedTCPListenersLocked() {
	if len(m.state.TCPListeners) != 0 {
		return
	}
	published := map[int]bool{}
	for _, c := range m.containers {
		if c.Name == "dock-traefik" && c.Labels[titleLabel] == gatewayTitle {
			for _, port := range c.PublishedTCP {
				published[port] = true
			}
		}
	}
	if len(published) == 0 {
		return
	}
	assigned := map[string]tcpListener{}
	for _, r := range m.requestedRoutesLocked() {
		if r.Protocol == "tcp" && r.Enabled && !r.Disabled && published[r.ListenPort] {
			assigned[routeKey(r.Owner, r.ID)] = tcpListener{Requested: r.ListenPort, Port: r.ListenPort}
		}
	}
	m.state.TCPListeners = assigned
}
