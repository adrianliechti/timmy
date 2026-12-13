package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
)

// A daemonNetwork is a network of Docker's as a network of Roomette's: the
// guests of its containers reach each other at their addresses and by their
// names, and nothing else does. bridge is the network of the containers that
// name none. host and none are no network of Roomette's: a container of host
// shares the host's localhost, and one of none has no network at all.
type daemonNetwork struct {
	rec     networkRecord
	builtin bool

	mu      sync.Mutex
	lan     *roomette.Network // The network itself, from the first guest on.
	members map[string]*networkMember
}

// A networkMember is a running container's part in a network.
type networkMember struct {
	name     string
	endpoint string
	link     *roomette.Network // The network as its guest has it.
	names    []string
}

type networkRecord struct {
	ID         string
	Name       string
	Driver     string
	Created    time.Time
	Internal   bool              `json:",omitempty"`
	Attachable bool              `json:",omitempty"`
	EnableIPv6 bool              `json:",omitempty"`
	Labels     map[string]string `json:",omitempty"`
	Options    map[string]string `json:",omitempty"`
}

// The addresses of a network of Roomette's, each of which has the same.
const (
	networkSubnet  = "192.168.127.0/24"
	networkPrefix  = 24
	networkSubnet6 = "fd00:6b77::/64"
)

func builtinNetworkID(name string) string {
	sum := sha256.Sum256([]byte("timmy network " + name))
	return hex.EncodeToString(sum[:])
}

// loadNetworks reads the networks that were created, and adds the three
// that every daemon has.
func (d *daemon) loadNetworks() error {
	for _, name := range []string{"bridge", "host", "none"} {
		driver := name
		if name == "none" {
			driver = "null"
		}
		n := &daemonNetwork{rec: networkRecord{ID: builtinNetworkID(name), Name: name, Driver: driver, Created: time.Now()}, builtin: true}
		d.networks[n.rec.ID] = n
	}
	entries, err := os.ReadDir(filepath.Join(d.state, "networks"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(d.state, "networks", entry.Name()))
		if err != nil || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var rec networkRecord
		if json.Unmarshal(data, &rec) == nil && rec.ID != "" {
			d.networks[rec.ID] = &daemonNetwork{rec: rec}
		}
	}
	return nil
}

func (n *daemonNetwork) save(state string) error {
	dir := filepath.Join(state, "networks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, n.rec.ID+".json"), func(w io.Writer) error { return json.NewEncoder(w).Encode(n.rec) })
}

// findNetwork finds a network by its name, its ID, or the start of its ID.
// "default" is bridge.
func (d *daemon) findNetwork(ref string) (*daemonNetwork, error) {
	if ref == "default" || ref == "" {
		ref = "bridge"
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if n, ok := d.networks[ref]; ok {
		return n, nil
	}
	for _, n := range d.networks {
		if n.rec.Name == ref {
			return n, nil
		}
	}
	var found *daemonNetwork
	for id, n := range d.networks {
		if strings.HasPrefix(id, ref) {
			if found != nil {
				return nil, notFound("network %s is ambiguous", ref)
			}
			found = n
		}
	}
	if found == nil {
		return nil, notFound("network %s not found", ref)
	}
	return found, nil
}

// The saved network record also determines access after a daemon restart.
func (n *daemonNetwork) policy() roomette.NetworkPolicy {
	if n.rec.Internal {
		return roomette.NetworkIsolated
	}
	return roomette.NetworkDefault
}

// join puts a container's guest on the network, with the names that the
// others find it by.
func (n *daemonNetwork) join(ctx context.Context, id, name string, names []string) (*networkMember, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.lan == nil {
		lan, err := roomette.NewNetworkWithPolicy(context.WithoutCancel(ctx), n.policy())
		if err != nil {
			return nil, err
		}
		n.lan = lan
	}
	link, err := n.lan.Join(names...)
	if err != nil {
		return nil, err
	}
	if n.members == nil {
		n.members = map[string]*networkMember{}
	}
	m := &networkMember{name: name, endpoint: randomID(), link: link, names: names}
	n.members[id] = m
	return m, nil
}

// leave takes a container off the network, and with it its published ports.
func (n *daemonNetwork) leave(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m, ok := n.members[id]; ok {
		m.link.Close()
		delete(n.members, id)
	}
}

// names returns the names of the containers on the network but one.
func (n *daemonNetwork) names(except string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var names []string
	for id, m := range n.members {
		if id != except {
			names = append(names, m.names...)
		}
	}
	return names
}

func (n *daemonNetwork) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, m := range n.members {
		m.link.Close()
		delete(n.members, id)
	}
	if n.lan != nil {
		n.lan.Close()
		n.lan = nil
	}
}

func (n *daemonNetwork) inspect() network.Inspect {
	n.mu.Lock()
	defer n.mu.Unlock()
	rec := n.rec
	i := network.Inspect{Network: network.Network{
		Name: rec.Name, ID: rec.ID, Created: rec.Created, Scope: "local", Driver: rec.Driver,
		EnableIPv4: rec.Driver == "bridge", EnableIPv6: rec.EnableIPv6, Internal: rec.Internal, Attachable: rec.Attachable,
		Options: cloneMap(rec.Options), Labels: cloneMap(rec.Labels),
		IPAM: network.IPAM{Driver: "default", Options: map[string]string{}, Config: []network.IPAMConfig{}},
	}, Containers: map[string]network.EndpointResource{}}
	if rec.Driver == "bridge" {
		i.IPAM.Config = []network.IPAMConfig{{Subnet: netip.MustParsePrefix(networkSubnet), Gateway: netip.MustParseAddr(roomette.GatewayIP)}}
	}
	for id, m := range n.members {
		r := network.EndpointResource{Name: m.name, EndpointID: m.endpoint}
		if ip, err := netip.ParseAddr(m.link.IP()); err == nil {
			r.IPv4Address = netip.PrefixFrom(ip, networkPrefix)
		}
		if ip, err := netip.ParseAddr(m.link.IPv6()); err == nil {
			r.IPv6Address = netip.PrefixFrom(ip, 64)
		}
		i.Containers[id] = r
	}
	return i
}

func cloneMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return maps.Clone(m)
}

func (d *daemon) listNetworks(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	d.mu.Lock()
	networks := slices.Collect(maps.Values(d.networks))
	d.mu.Unlock()
	slices.SortFunc(networks, func(a, b *daemonNetwork) int { return strings.Compare(a.rec.Name, b.rec.Name) })
	list := []network.Inspect{}
	for _, n := range networks {
		rec := n.rec
		kind := "custom"
		if n.builtin {
			kind = "builtin"
		}
		if !f.match("name", func(v string) bool { return strings.Contains(rec.Name, v) }) ||
			!f.match("id", func(v string) bool { return strings.HasPrefix(rec.ID, v) }) ||
			!f.match("driver", func(v string) bool { return rec.Driver == v }) ||
			!f.match("type", func(v string) bool { return v == kind }) ||
			!f.match("scope", func(v string) bool { return v == "local" }) ||
			!f.labels(rec.Labels) {
			continue
		}
		i := n.inspect()
		// A list has the containers of a network since API 1.28, but
		// Docker leaves them out.
		i.Containers = map[string]network.EndpointResource{}
		list = append(list, i)
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (d *daemon) inspectNetwork(w http.ResponseWriter, r *http.Request) error {
	n, err := d.findNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, n.inspect())
	return nil
}

func (d *daemon) createNetwork(w http.ResponseWriter, r *http.Request) error {
	var req network.CreateRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Name == "" {
		return badRequest("a network needs a name")
	}
	if !volumeName.MatchString(req.Name) {
		return badRequest("invalid network name %q", req.Name)
	}
	switch req.Driver {
	case "", "bridge":
	default:
		return badRequest("timmy has bridge networks only, not %s", req.Driver)
	}
	d.mu.Lock()
	for _, n := range d.networks {
		if n.rec.Name == req.Name {
			d.mu.Unlock()
			return conflict("network with name %s already exists", req.Name)
		}
	}
	n := &daemonNetwork{rec: networkRecord{
		ID: randomID(), Name: req.Name, Driver: "bridge", Created: time.Now(),
		Internal: req.Internal, Attachable: req.Attachable, EnableIPv6: req.EnableIPv6 != nil && *req.EnableIPv6,
		Labels: req.Labels, Options: req.Options,
	}}
	if err := n.save(d.state); err != nil {
		d.mu.Unlock()
		return err
	}
	d.networks[n.rec.ID] = n
	d.mu.Unlock()
	d.events.publish(events.NetworkEventType, events.ActionCreate, n.rec.ID, map[string]string{"name": n.rec.Name, "type": "bridge"})
	writeJSON(w, http.StatusCreated, network.CreateResponse{ID: n.rec.ID})
	return nil
}

// removeNetwork deletes a network that no container runs on. The containers
// that name it but do not run cannot start again.
func (d *daemon) removeNetwork(w http.ResponseWriter, r *http.Request) error {
	n, err := d.findNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := d.deleteNetwork(n); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *daemon) deleteNetwork(n *daemonNetwork) error {
	if n.builtin {
		return apiError{http.StatusForbidden, fmt.Errorf("%s is a pre-defined network and cannot be removed", n.rec.Name)}
	}
	n.mu.Lock()
	active := len(n.members)
	n.mu.Unlock()
	if active > 0 {
		return apiError{http.StatusForbidden, fmt.Errorf("error while removing network: network %s id %s has active endpoints", n.rec.Name, n.rec.ID)}
	}
	d.mu.Lock()
	delete(d.networks, n.rec.ID)
	d.mu.Unlock()
	n.close()
	os.Remove(filepath.Join(d.state, "networks", n.rec.ID+".json"))
	d.events.publish(events.NetworkEventType, events.ActionDestroy, n.rec.ID, map[string]string{"name": n.rec.Name, "type": n.rec.Driver})
	return nil
}

func (d *daemon) pruneNetworks(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	d.mu.Lock()
	networks := slices.Collect(maps.Values(d.networks))
	containers := slices.Collect(maps.Values(d.containers))
	d.mu.Unlock()
	used := map[string]bool{}
	for _, c := range containers {
		c.mu.Lock()
		for _, ep := range c.rec.Networks {
			used[ep.NetworkID] = true
		}
		c.mu.Unlock()
	}
	report := network.PruneReport{NetworksDeleted: []string{}}
	for _, n := range networks {
		if n.builtin || used[n.rec.ID] || !f.labels(n.rec.Labels) {
			continue
		}
		if d.deleteNetwork(n) == nil {
			report.NetworksDeleted = append(report.NetworksDeleted, n.rec.Name)
		}
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}

// connectNetwork adds a network to a container that does not run. A guest
// has one network, so a container that runs takes no other.
func (d *daemon) connectNetwork(w http.ResponseWriter, r *http.Request) error {
	n, err := d.findNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req network.ConnectRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	c, err := d.findContainer(req.Container)
	if err != nil {
		return err
	}
	if n.builtin && n.rec.Name != "bridge" {
		return badRequest("container cannot be connected to network %s", n.rec.Name)
	}
	c.mu.Lock()
	if c.run != nil {
		c.mu.Unlock()
		return apiError{http.StatusForbidden, fmt.Errorf("timmy cannot connect a running container to another network: stop %s first", c.rec.Name)}
	}
	ep := req.EndpointConfig
	if ep == nil {
		ep = &network.EndpointSettings{}
	}
	ep.NetworkID = n.rec.ID
	if c.rec.Networks == nil {
		c.rec.Networks = map[string]*network.EndpointSettings{}
	}
	c.rec.Networks[n.rec.Name] = ep
	err = c.saveLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	d.events.publish(events.NetworkEventType, events.ActionConnect, n.rec.ID, map[string]string{"name": n.rec.Name, "type": n.rec.Driver, "container": c.id()})
	w.WriteHeader(http.StatusOK)
	return nil
}

func (d *daemon) disconnectNetwork(w http.ResponseWriter, r *http.Request) error {
	n, err := d.findNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req network.DisconnectRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	c, err := d.findContainer(req.Container)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.run != nil && !req.Force {
		c.mu.Unlock()
		return apiError{http.StatusForbidden, fmt.Errorf("timmy cannot disconnect a running container from its network: stop %s first", c.rec.Name)}
	}
	delete(c.rec.Networks, n.rec.Name)
	err = c.saveLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	d.events.publish(events.NetworkEventType, events.ActionDisconnect, n.rec.ID, map[string]string{"name": n.rec.Name, "type": n.rec.Driver, "container": c.id()})
	w.WriteHeader(http.StatusOK)
	return nil
}
