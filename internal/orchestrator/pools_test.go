package orchestrator

import (
	"testing"

	"github.com/sortie-ai/sortie/internal/config"
)

func TestHostPoolsCapacityAndRelease(t *testing.T) {
	t.Parallel()

	def := NewHostPool([]string{"linux-1"}, 1)
	pools := NewHostPools(def)
	pools.ApplyNamed([]config.WorkerPool{
		{Name: "local", Local: true},
		{Name: "macos", SSHHosts: []string{"mac-1"}, MaxPerHost: 1},
	})

	if !pools.HasNamed() {
		t.Fatal("HasNamed() = false, want true")
	}
	if pools.For("") != def || pools.For("default") != def || pools.For("missing") != def {
		t.Fatal("For() did not return the default pool")
	}

	mac := pools.For("macos")
	if host, ok := mac.AcquireHost("build-1", ""); !ok || host != "mac-1" {
		t.Fatalf("AcquireHost(build-1) = (%q, %v), want (mac-1, true)", host, ok)
	}
	if _, ok := mac.AcquireHost("build-2", ""); ok {
		t.Fatal("AcquireHost(build-2) = true, want false at the pool cap")
	}
	if mac.HasCapacity() {
		t.Fatal("HasCapacity() = true, want false")
	}

	local := pools.For("local")
	if host, ok := local.AcquireHost("eng-1", ""); !ok || host != "" {
		t.Fatalf("local AcquireHost = (%q, %v), want (\"\", true)", host, ok)
	}
	if !local.HasCapacity() || local.IsSSHEnabled() {
		t.Fatal("local pool lost capacity or became remote")
	}
	if local.Used() != 1 {
		t.Errorf("local Used() = %d, want 1", local.Used())
	}
	if _, ok := local.Snapshot()[""]; ok {
		t.Error("Snapshot() recorded the local assignment")
	}

	accounts := pools.Accounts()
	if len(accounts) != 3 || accounts[0].Name != "default" || accounts[1].Name != "local" || accounts[2].Name != "macos" {
		t.Fatalf("Accounts() names = %+v, want default, local, macos", accounts)
	}
	if !accounts[1].Local || accounts[1].Used != 1 || accounts[1].Capacity != nil || len(accounts[1].Hosts) != 0 {
		t.Errorf("local account = %+v, want local used 1 and no capacity", accounts[1])
	}
	if accounts[2].Used != 1 || accounts[2].Capacity == nil || *accounts[2].Capacity != 1 {
		t.Errorf("macos account = %+v, want used 1 capacity 1", accounts[2])
	}
	if len(accounts[2].Hosts) != 1 || accounts[2].Hosts[0].Host != "mac-1" || accounts[2].Hosts[0].Used != 1 || accounts[2].Hosts[0].Limit == nil || *accounts[2].Hosts[0].Limit != 1 {
		t.Errorf("macos hosts = %+v, want mac-1 used 1 limit 1", accounts[2].Hosts)
	}

	pools.Release("build-1")
	pools.Release("eng-1")
	if mac.Used() != 0 || local.Used() != 0 || !mac.HasCapacity() {
		t.Fatalf("after Release, macos used %d capacity %v, local used %d", mac.Used(), mac.HasCapacity(), local.Used())
	}
	if host, ok := mac.AcquireHost("build-3", "mac-1"); !ok || host != "mac-1" {
		t.Fatalf("AcquireHost after release = (%q, %v), want (mac-1, true)", host, ok)
	}
}

func TestHostPoolsOmitWhenUnnamed(t *testing.T) {
	t.Parallel()

	pools := NewHostPools(NewHostPool([]string{"linux-1"}, 2))
	if pools.Accounts() != nil {
		t.Fatalf("Accounts() = %+v, want nil without named pools", pools.Accounts())
	}
	pools.ApplyNamed(nil)
	if pools.HasNamed() || pools.Accounts() != nil {
		t.Fatal("ApplyNamed(nil) left named pools in place")
	}
	if _, ok := pools.Default().AcquireHost("iss-1", ""); !ok || pools.Default().HostFor("iss-1") != "linux-1" {
		t.Fatal("the default pool did not keep worker.ssh_hosts")
	}
}

func TestHostPoolsRetiredUntilRelease(t *testing.T) {
	t.Parallel()

	pools := NewHostPools(NewHostPool(nil, 0))
	pools.ApplyNamed([]config.WorkerPool{{Name: "macos", SSHHosts: []string{"mac-1"}, MaxPerHost: 1}})
	if _, ok := pools.For("macos").AcquireHost("build-1", ""); !ok {
		t.Fatal("AcquireHost() = false, want true")
	}
	pools.ApplyNamed(nil)
	if pools.HasNamed() {
		t.Fatal("HasNamed() = true after the pool was removed")
	}
	if pools.For("macos").IsSSHEnabled() {
		t.Fatal("For(macos) returned the retired pool")
	}
	accounts := pools.Accounts()
	if len(accounts) != 2 || !accounts[1].Retired || accounts[1].Used != 1 {
		t.Fatalf("Accounts() = %+v, want the retired pool still counting", accounts)
	}
	usage := pools.HostUsage()
	if usage["mac-1"] != 1 {
		t.Fatalf("HostUsage() = %v, want mac-1 still at 1", usage)
	}
	pools.Release("build-1")
	pools.pruneRetired()
	if pools.Accounts() != nil {
		t.Fatalf("Accounts() after drain = %+v, want nil", pools.Accounts())
	}
	if got := pools.HostUsage()["mac-1"]; got != 0 {
		t.Errorf("HostUsage()[mac-1] = %d after drain, want 0", got)
	}
}

func TestLocalAcquireCountsAndReleases(t *testing.T) {
	t.Parallel()

	hp := NewHostPool(nil, 0)
	if host, ok := hp.AcquireHost("iss-1", "preferred"); !ok || host != "" || hp.Used() != 1 {
		t.Fatalf("AcquireHost() = (%q, %v) used %d, want (\"\", true) used 1", host, ok, hp.Used())
	}
	hp.ReleaseHost("iss-1")
	if hp.Used() != 0 || hp.HostFor("iss-1") != "" {
		t.Fatalf("after ReleaseHost, used %d host %q", hp.Used(), hp.HostFor("iss-1"))
	}
	if len(hp.Snapshot()) != 0 {
		t.Errorf("Snapshot() = %v, want empty", hp.Snapshot())
	}
}
