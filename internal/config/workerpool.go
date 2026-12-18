package config

import (
	"fmt"
	"maps"
	"slices"
)

// DefaultWorkerPoolName is the pool a rule uses when it sets no
// worker_pool. It is the pool built from worker.ssh_hosts.
const DefaultWorkerPoolName = "default"

// WorkerPool is one named place agents of a dispatch rule run. A pool
// is either local or a list of SSH hosts, never both and never neither.
type WorkerPool struct {
	// Name is the pool's identifier. It matches a rule name.
	Name string

	// Local is true when agents of this pool run on the orchestrator host.
	Local bool

	// SSHHosts is the remote hosts, in declared order, with duplicates
	// and empty entries removed. Nil for a local pool.
	SSHHosts []string

	// MaxPerHost is the per-host concurrency cap. Zero means unlimited.
	// A local pool ignores it.
	MaxPerHost int
}

// poolKeyAllowed is the closed set of keys a pool definition accepts.
var poolKeyAllowed = map[string]bool{
	"local":                   true,
	"ssh_hosts":               true,
	"max_concurrent_per_host": true,
}

// ParseWorkerPools reads worker.pools and checks that every
// dispatch rule's worker_pool names one of them. A nil worker section,
// or a section that omits pools, yields a nil list. A rule that omits
// worker_pool uses the default pool and is not checked here. rules may
// be nil when only the pool definitions are being read.
func ParseWorkerPools(worker map[string]any, rules []DispatchRule) ([]WorkerPool, error) {
	raw, present := worker["pools"]
	if worker == nil || !present || raw == nil {
		return nil, checkWorkerPoolRefs(nil, rules)
	}
	defs, ok := raw.(map[string]any)
	if !ok {
		return nil, &ConfigError{
			Field:   "worker.pools",
			Message: "expected a map, got " + describeExtensionValue(raw),
		}
	}

	names := slices.Sorted(maps.Keys(defs))
	pools := make([]WorkerPool, 0, len(names))
	known := make(map[string]struct{}, len(names))
	for _, name := range names {
		pool, err := parseWorkerPool(name, defs[name])
		if err != nil {
			return nil, err
		}
		pools = append(pools, pool)
		known[pool.Name] = struct{}{}
	}
	if err := checkWorkerPoolRefs(known, rules); err != nil {
		return nil, err
	}
	return pools, nil
}

func parseWorkerPool(name string, raw any) (WorkerPool, error) {
	field := "worker.pools." + name
	if name == DefaultWorkerPoolName || !ruleNamePattern.MatchString(name) {
		message := "must match " + ruleNamePattern.String()
		if name == DefaultWorkerPoolName {
			message = `pool name "default" is reserved`
		}
		return WorkerPool{}, &ConfigError{Field: field, Message: message}
	}
	def, ok := raw.(map[string]any)
	if !ok {
		return WorkerPool{}, &ConfigError{
			Field:   field,
			Message: "expected a map, got " + describeExtensionValue(raw),
		}
	}
	for key := range def {
		if !poolKeyAllowed[key] {
			return WorkerPool{}, &ConfigError{
				Field:   field + "." + key,
				Message: "unknown key",
			}
		}
	}

	local, err := parsePoolLocal(def, field+".local")
	if err != nil {
		return WorkerPool{}, err
	}
	hosts, hostsSet, err := parsePoolHosts(def, field+".ssh_hosts")
	if err != nil {
		return WorkerPool{}, err
	}
	maxPerHost, err := parsePoolMax(def, field+".max_concurrent_per_host")
	if err != nil {
		return WorkerPool{}, err
	}

	switch {
	case local && hostsSet:
		return WorkerPool{}, &ConfigError{
			Field:   field,
			Message: "sets both local and ssh_hosts; set exactly one",
		}
	case !local && len(hosts) == 0:
		return WorkerPool{}, &ConfigError{
			Field:   field,
			Message: "sets neither local nor ssh_hosts; set exactly one",
		}
	}

	return WorkerPool{
		Name:       name,
		Local:      local,
		SSHHosts:   hosts,
		MaxPerHost: maxPerHost,
	}, nil
}

func parsePoolLocal(def map[string]any, field string) (bool, error) {
	raw, present := def["local"]
	if !present || raw == nil {
		return false, nil
	}
	local, ok := raw.(bool)
	if !ok {
		return false, &ConfigError{Field: field, Message: "must be a true/false value"}
	}
	return local, nil
}

// parsePoolHosts reports the host list and whether the key was set to
// a non-null value. An empty list is set, so a local pool that also
// writes ssh_hosts is rejected as both.
func parsePoolHosts(def map[string]any, field string) ([]string, bool, error) {
	raw, present := def["ssh_hosts"]
	if !present || raw == nil {
		return nil, false, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, true, &ConfigError{
			Field:   field,
			Message: "expected a list, got " + describeExtensionValue(raw),
		}
	}
	var hosts []string
	seen := map[string]struct{}{}
	for i, elem := range list {
		host, ok := elem.(string)
		if !ok {
			return nil, true, &ConfigError{
				Field:   fmt.Sprintf("%s[%d]", field, i),
				Message: "must be a string",
			}
		}
		if host == "" {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	return hosts, true, nil
}

func parsePoolMax(def map[string]any, field string) (int, error) {
	raw, present := def["max_concurrent_per_host"]
	if !present || raw == nil {
		return 0, nil
	}
	n, err := coerceInt(raw)
	if err != nil || n <= 0 {
		return 0, &ConfigError{Field: field, Message: "must be a positive integer"}
	}
	return n, nil
}

func checkWorkerPoolRefs(known map[string]struct{}, rules []DispatchRule) error {
	for i, rule := range rules {
		if rule.WorkerPool == "" {
			continue
		}
		if _, ok := known[rule.WorkerPool]; ok {
			continue
		}
		return &ConfigError{
			Field:   fmt.Sprintf("dispatch.rules[%d].worker_pool", i),
			Message: fmt.Sprintf("unknown worker pool %q", rule.WorkerPool),
		}
	}
	return nil
}
