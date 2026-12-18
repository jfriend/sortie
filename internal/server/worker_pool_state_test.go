package server

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/sortie-ai/sortie/internal/orchestrator"
	"github.com/sortie-ai/sortie/internal/sentence"
)

func TestStateWorkerPools(t *testing.T) {
	t.Parallel()

	state := orchestrator.NewState(5000, 4, 0, nil, orchestrator.AgentTotals{})
	snap := orchestrator.RuntimeSnapshot(state, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	body, err := json.Marshal(toStateResponse(snap, sentence.Context{}, nil))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if bytes.Contains(body, []byte("worker_pools")) {
		t.Fatalf("state JSON = %s, want worker_pools omitted when no pool is named", body)
	}

	limit := 2
	state.WorkerPools = []orchestrator.WorkerPoolAccount{
		{Name: "default", Local: true, Used: 0, Hosts: []orchestrator.WorkerPoolHostUsage{}},
		{Name: "macos", Used: 1, Capacity: &limit, Hosts: []orchestrator.WorkerPoolHostUsage{{Host: "mac-1", Used: 1, Limit: &limit}}},
	}
	snap = orchestrator.RuntimeSnapshot(state, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	body, err = json.Marshal(toStateResponse(snap, sentence.Context{}, nil))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded struct {
		WorkerPools []struct {
			Name     string `json:"name"`
			Local    bool   `json:"local"`
			Used     int    `json:"used"`
			Capacity *int   `json:"capacity"`
			Hosts    []struct {
				Host  string `json:"host"`
				Used  int    `json:"used"`
				Limit *int   `json:"limit"`
			} `json:"hosts"`
		} `json:"worker_pools"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("Unmarshal %s: %v", body, err)
	}
	if len(decoded.WorkerPools) != 2 || decoded.WorkerPools[0].Name != "default" || !decoded.WorkerPools[0].Local || decoded.WorkerPools[0].Capacity != nil {
		t.Fatalf("worker_pools = %+v, want the default local pool with no capacity", decoded.WorkerPools)
	}
	mac := decoded.WorkerPools[1]
	if mac.Name != "macos" || mac.Used != 1 || mac.Capacity == nil || *mac.Capacity != 2 || len(mac.Hosts) != 1 || mac.Hosts[0].Host != "mac-1" || mac.Hosts[0].Used != 1 {
		t.Fatalf("macos = %+v, want used 1 of 2 on mac-1", mac)
	}
}
