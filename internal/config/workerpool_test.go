package config

import (
	"errors"
	"strings"
	"testing"
)

func TestParseWorkerPools(t *testing.T) {
	t.Parallel()

	macos := map[string]any{
		"ssh_hosts":               []any{"mac-build-1", "mac-build-2", "mac-build-1", ""},
		"max_concurrent_per_host": 2,
	}
	local := map[string]any{"local": true}

	tests := []struct {
		name    string
		worker  map[string]any
		rules   []DispatchRule
		want    []WorkerPool
		wantErr string
	}{
		{name: "nil section", worker: nil},
		{name: "omitted pools", worker: map[string]any{"ssh_hosts": []any{"build-linux-1"}}},
		{
			name:   "null pools",
			worker: map[string]any{"pools": nil},
		},
		{
			name:   "local and ssh pools",
			worker: map[string]any{"pools": map[string]any{"local": local, "macos": macos}},
			want: []WorkerPool{
				{Name: "local", Local: true},
				{Name: "macos", SSHHosts: []string{"mac-build-1", "mac-build-2"}, MaxPerHost: 2},
			},
		},
		{
			name:    "pools not a map",
			worker:  map[string]any{"pools": []any{}},
			wantErr: "worker.pools",
		},
		{
			name:    "reserved name",
			worker:  map[string]any{"pools": map[string]any{"default": local}},
			wantErr: `worker.pools.default: pool name "default" is reserved`,
		},
		{
			name:    "bad name",
			worker:  map[string]any{"pools": map[string]any{"MacOS": local}},
			wantErr: "worker.pools.MacOS",
		},
		{
			name:    "body not a map",
			worker:  map[string]any{"pools": map[string]any{"local": true}},
			wantErr: "worker.pools.local: expected a map",
		},
		{
			name:    "unknown key",
			worker:  map[string]any{"pools": map[string]any{"local": map[string]any{"local": true, "region": "a"}}},
			wantErr: "worker.pools.local.region: unknown key",
		},
		{
			name:    "local not a bool",
			worker:  map[string]any{"pools": map[string]any{"local": map[string]any{"local": "yes"}}},
			wantErr: "worker.pools.local.local: must be a true/false value",
		},
		{
			name:    "both local and hosts",
			worker:  map[string]any{"pools": map[string]any{"box": map[string]any{"local": true, "ssh_hosts": []any{}}}},
			wantErr: "worker.pools.box: sets both local and ssh_hosts",
		},
		{
			name:    "neither",
			worker:  map[string]any{"pools": map[string]any{"box": map[string]any{}}},
			wantErr: "worker.pools.box: sets neither local nor ssh_hosts",
		},
		{
			name:    "empty host list",
			worker:  map[string]any{"pools": map[string]any{"box": map[string]any{"ssh_hosts": []any{""}}}},
			wantErr: "sets neither local nor ssh_hosts",
		},
		{
			name:    "hosts not a list",
			worker:  map[string]any{"pools": map[string]any{"box": map[string]any{"ssh_hosts": "mac-1"}}},
			wantErr: "worker.pools.box.ssh_hosts: expected a list",
		},
		{
			name:    "host not a string",
			worker:  map[string]any{"pools": map[string]any{"box": map[string]any{"ssh_hosts": []any{1}}}},
			wantErr: "worker.pools.box.ssh_hosts[0]: must be a string",
		},
		{
			name:    "max not positive",
			worker:  map[string]any{"pools": map[string]any{"box": map[string]any{"ssh_hosts": []any{"mac-1"}, "max_concurrent_per_host": 0}}},
			wantErr: "worker.pools.box.max_concurrent_per_host: must be a positive integer",
		},
		{
			name:   "local false with hosts is an ssh pool",
			worker: map[string]any{"pools": map[string]any{"box": map[string]any{"local": false, "ssh_hosts": []any{"mac-1"}}}},
			want:   []WorkerPool{{Name: "box", SSHHosts: []string{"mac-1"}}},
		},
		{
			name:   "max on a local pool is kept and does not make it remote",
			worker: map[string]any{"pools": map[string]any{"box": map[string]any{"local": true, "max_concurrent_per_host": float64(3)}}},
			want:   []WorkerPool{{Name: "box", Local: true, MaxPerHost: 3}},
		},
		{
			name:    "unknown reference",
			worker:  map[string]any{"pools": map[string]any{"local": local}},
			rules:   []DispatchRule{{Name: "engine", WorkerPool: "macos"}, {Name: "other", WorkerPool: "nope"}},
			wantErr: `dispatch.rules[0].worker_pool: unknown worker pool "macos"`,
		},
		{
			name:   "known reference and a default rule",
			worker: map[string]any{"pools": map[string]any{"local": local}},
			rules:  []DispatchRule{{Name: "engine", WorkerPool: "local"}, {Name: "rest"}},
			want:   []WorkerPool{{Name: "local", Local: true}},
		},
		{
			name:    "reference with no pools",
			rules:   []DispatchRule{{Name: "engine", WorkerPool: "local"}},
			wantErr: `dispatch.rules[0].worker_pool: unknown worker pool "local"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseWorkerPools(tt.worker, tt.rules)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseWorkerPools() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseWorkerPools() error = %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("ParseWorkerPools() = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i].Name != tt.want[i].Name || got[i].Local != tt.want[i].Local || got[i].MaxPerHost != tt.want[i].MaxPerHost || strings.Join(got[i].SSHHosts, ",") != strings.Join(tt.want[i].SSHHosts, ",") {
					t.Errorf("pool %d = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestDispatchRuleWorkerPool(t *testing.T) {
	t.Parallel()

	rules := func(t *testing.T, rule map[string]any) ([]DispatchRule, error) {
		t.Helper()
		got, err := BuildDispatchConfig(map[string]any{
			"dispatch": map[string]any{"rules": []any{rule}},
		}, mkDispatchDir(t), alwaysRegistered, "mock")
		if err != nil {
			return nil, err
		}
		return got.Rules, nil
	}

	got, err := rules(t, map[string]any{"name": "engine", "agent": "mock", "worker_pool": "local"})
	if err != nil {
		t.Fatalf("BuildDispatchConfig() error = %v", err)
	}
	if len(got) != 1 || got[0].WorkerPool != "local" {
		t.Fatalf("WorkerPool = %+v, want local", got)
	}

	bare, err := rules(t, map[string]any{"name": "engine", "agent": "mock"})
	if err != nil {
		t.Fatalf("BuildDispatchConfig() without worker_pool error = %v", err)
	}
	if bare[0].WorkerPool != "" {
		t.Errorf("WorkerPool = %q, want empty", bare[0].WorkerPool)
	}

	for _, tt := range []struct {
		name string
		rule map[string]any
		want string
	}{
		{"null", map[string]any{"name": "engine", "agent": "mock", "worker_pool": nil}, "dispatch.rules[0].worker_pool"},
		{"blank", map[string]any{"name": "engine", "agent": "mock", "worker_pool": ""}, "dispatch.rules[0].worker_pool"},
		{"number", map[string]any{"name": "engine", "agent": "mock", "worker_pool": 1}, "dispatch.rules[0].worker_pool"},
		{"unnamed", map[string]any{"agent": "mock", "worker_pool": "local"}, "a rule that sets worker_pool must have a name"},
		{"only the pool", map[string]any{"name": "engine", "worker_pool": "local"}, "rule must specify at least one of match"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := rules(t, tt.rule)
			var cfgErr *ConfigError
			if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("BuildDispatchConfig() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestWorkerPoolHostsExpandEnv(t *testing.T) {
	t.Setenv("SORTIE_TEST_POOL_HOST", "mac-build-1")

	cfg, err := NewServiceConfig(map[string]any{
		"worker": map[string]any{
			"ssh_hosts": []any{"$SORTIE_TEST_POOL_HOST"},
			"pools": map[string]any{
				"macos": map[string]any{"ssh_hosts": []any{"${SORTIE_TEST_POOL_HOST}", "literal-host"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewServiceConfig() error = %v", err)
	}
	if got := strings.Join(WorkerSSHHosts(cfg.ExtensionSection("worker")), ","); got != "mac-build-1" {
		t.Fatalf("worker.ssh_hosts = %q, want mac-build-1", got)
	}
	pools, err := ParseWorkerPools(cfg.ExtensionSection("worker"), nil)
	if err != nil {
		t.Fatalf("ParseWorkerPools() error = %v", err)
	}
	if len(pools) != 1 || strings.Join(pools[0].SSHHosts, ",") != "mac-build-1,literal-host" {
		t.Fatalf("pools = %+v, want macos hosts mac-build-1,literal-host", pools)
	}
}
