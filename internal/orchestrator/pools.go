package orchestrator

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sortie-ai/sortie/internal/config"
)

// HostPools is the default host pool plus every named pool. The default
// pool is the one built from worker.ssh_hosts. Not safe for concurrent
// access; every method runs on the event loop.
type HostPools struct {
	def     *HostPool
	named   map[string]*HostPool
	retired map[string]*HostPool
}

// NewHostPools wraps the default pool. Named pools are added with ApplyNamed.
func NewHostPools(def *HostPool) *HostPools {
	return &HostPools{def: def}
}

// Default returns the pool built from worker.ssh_hosts.
func (p *HostPools) Default() *HostPool {
	if p == nil {
		return nil
	}
	return p.def
}

// For returns the named pool, or the default pool when name is empty,
// names the default pool, or names nothing currently configured. A
// removed pool that still has assignments is not returned here; new
// acquires use a configured pool.
func (p *HostPools) For(name string) *HostPool {
	if p == nil {
		return nil
	}
	if name == "" || name == config.DefaultWorkerPoolName {
		return p.def
	}
	if hp, ok := p.named[name]; ok {
		return hp
	}
	return p.def
}

// HasNamed reports whether any named pool is configured.
func (p *HostPools) HasNamed() bool {
	return p != nil && len(p.named) > 0
}

// ApplyNamed replaces the named pools with defs. A pool that disappears
// while it still has assignments is kept as retired until Release drains
// it, so the host gauge can fall to zero. A pool that returns is taken
// back from the retired set with its assignments intact.
func (p *HostPools) ApplyNamed(defs []config.WorkerPool) {
	if p == nil {
		return
	}
	if p.named == nil {
		p.named = map[string]*HostPool{}
	}
	if p.retired == nil {
		p.retired = map[string]*HostPool{}
	}
	keep := make(map[string]config.WorkerPool, len(defs))
	for _, def := range defs {
		keep[def.Name] = def
	}
	for name, hp := range p.named {
		if _, ok := keep[name]; ok {
			continue
		}
		if hp.Used() > 0 {
			p.retired[name] = hp
		}
		delete(p.named, name)
	}
	for name, def := range keep {
		hosts, maxPerHost := poolRuntime(def)
		if hp, ok := p.named[name]; ok {
			hp.Update(hosts, maxPerHost)
			continue
		}
		if hp, ok := p.retired[name]; ok {
			hp.Update(hosts, maxPerHost)
			p.named[name] = hp
			delete(p.retired, name)
			continue
		}
		p.named[name] = NewHostPool(hosts, maxPerHost)
	}
}

// poolRuntime returns the host list and cap a pool acquires against.
// A local pool has no hosts and an unlimited cap.
func poolRuntime(def config.WorkerPool) ([]string, int) {
	if def.Local {
		return nil, 0
	}
	return def.SSHHosts, def.MaxPerHost
}

// Release drops issueID's assignment from every pool. A pool that does
// not hold it treats the call as a no-op.
func (p *HostPools) Release(issueID string) {
	if p == nil {
		return
	}
	if p.def != nil {
		p.def.ReleaseHost(issueID)
	}
	for _, hp := range p.named {
		hp.ReleaseHost(issueID)
	}
	for _, hp := range p.retired {
		hp.ReleaseHost(issueID)
	}
}

// pruneRetired drops retired pools that no longer hold an assignment.
// Call it after the host gauge has been published, so a pool that just
// drained is emitted at zero before it disappears.
func (p *HostPools) pruneRetired() {
	if p == nil {
		return
	}
	for name, hp := range p.retired {
		if hp.Used() == 0 {
			delete(p.retired, name)
		}
	}
}

// HostUsage sums the per-host session counts of the default pool, the
// named pools, and any retired pool. A host that appears in more than
// one pool contributes the sum. The local assignment is not a host and
// is omitted.
func (p *HostPools) HostUsage() map[string]int {
	if p == nil {
		return nil
	}
	usage := map[string]int{}
	add := func(hp *HostPool) {
		if hp == nil {
			return
		}
		for host, count := range hp.Snapshot() {
			usage[host] += count
		}
	}
	add(p.def)
	for _, hp := range p.named {
		add(hp)
	}
	for _, hp := range p.retired {
		add(hp)
	}
	return usage
}

// WorkerPoolHostUsage is one host's session count and cap.
type WorkerPoolHostUsage struct {
	Host  string `json:"host"`
	Used  int    `json:"used"`
	Limit *int   `json:"limit,omitempty"`
}

// WorkerPoolAccount is one pool's capacity and current usage.
type WorkerPoolAccount struct {
	Name string `json:"name"`

	// Local is true when the pool runs on the orchestrator host.
	Local bool `json:"local"`

	// Used is the number of issues holding an assignment.
	Used int `json:"used"`

	// Capacity is the pool's total slots when every host has a finite
	// cap. Nil when the pool is local or the per-host cap is unlimited.
	Capacity *int `json:"capacity,omitempty"`

	// Hosts is the configured hosts plus any host still holding an
	// assignment after it left the list. Empty, never null, for a local pool.
	Hosts []WorkerPoolHostUsage `json:"hosts"`

	// Retired is true while the pool has been removed and still holds
	// an assignment.
	Retired bool `json:"retired,omitempty"`
}

// Accounts returns the default pool and every named pool, then any
// retired pool, in name order within each group. Nil when no named
// pool is configured and none is retired, so a workflow that omits
// worker.pools publishes nothing.
func (p *HostPools) Accounts() []WorkerPoolAccount {
	if p == nil || (len(p.named) == 0 && len(p.retired) == 0) {
		return nil
	}
	out := make([]WorkerPoolAccount, 0, 1+len(p.named)+len(p.retired))
	out = append(out, accountOf(config.DefaultWorkerPoolName, p.def, false))
	for _, name := range slices.Sorted(maps.Keys(p.named)) {
		out = append(out, accountOf(name, p.named[name], false))
	}
	for _, name := range slices.Sorted(maps.Keys(p.retired)) {
		out = append(out, accountOf(name, p.retired[name], true))
	}
	return out
}

func accountOf(name string, hp *HostPool, retired bool) WorkerPoolAccount {
	acct := WorkerPoolAccount{
		Name:    name,
		Local:   hp == nil || !hp.IsSSHEnabled(),
		Used:    hp.Used(),
		Hosts:   []WorkerPoolHostUsage{},
		Retired: retired,
	}
	if acct.Local || hp == nil {
		return acct
	}
	limit := hp.Limit()
	hosts := hp.Hosts()
	usage := hp.Snapshot()
	finite := limit > 0
	if finite {
		total := limit * len(hosts)
		acct.Capacity = &total
	}
	acct.Hosts = make([]WorkerPoolHostUsage, 0, len(hosts))
	for _, host := range hosts {
		acct.Hosts = append(acct.Hosts, hostUsage(host, usage[host], limit, finite))
	}
	var extra []string
	for host := range usage {
		if host == "" || slices.Contains(hosts, host) {
			continue
		}
		extra = append(extra, host)
	}
	slices.Sort(extra)
	for _, host := range extra {
		acct.Hosts = append(acct.Hosts, hostUsage(host, usage[host], limit, finite))
		if finite {
			total := *acct.Capacity + limit
			acct.Capacity = &total
		}
	}
	return acct
}

func hostUsage(host string, used, limit int, finite bool) WorkerPoolHostUsage {
	row := WorkerPoolHostUsage{Host: host, Used: used}
	if finite {
		n := limit
		row.Limit = &n
	}
	return row
}

// signature identifies the configured pools without their usage, so a
// log of the configuration is not repeated on every tick.
func (p *HostPools) signature() string {
	if p == nil {
		return ""
	}
	var b strings.Builder
	write := func(name string, hp *HostPool) {
		local := hp == nil || !hp.IsSSHEnabled()
		fmt.Fprintf(&b, "%s|%t|%d|", name, local, hp.Limit())
		if hp != nil {
			for _, host := range hp.Hosts() {
				b.WriteString(host)
				b.WriteByte(',')
			}
		}
		b.WriteByte(';')
	}
	write(config.DefaultWorkerPoolName, p.def)
	for _, name := range slices.Sorted(maps.Keys(p.named)) {
		write(name, p.named[name])
	}
	return b.String()
}
