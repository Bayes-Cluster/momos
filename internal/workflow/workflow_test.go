package workflow

import (
	"strings"
	"testing"

	"github.com/Bayes-Cluster/momos/internal/config"
	"github.com/Bayes-Cluster/momos/internal/provider"
)

func TestServerPlacementRespectsPinnedCapacityAndDistributesServers(t *testing.T) {
	snap := &provider.InfraSnapshot{
		Nodes: []provider.Host{
			{Name: "a", Online: true, CPU: 8, MemoryAvailable: 8 << 30},
			{Name: "b", Online: true, CPU: 8, MemoryAvailable: 4 << 30},
			{Name: "c", Online: true, CPU: 8, MemoryAvailable: 4 << 30},
		},
		Storages: []provider.Storage{
			{Name: "pool", Node: "a", Content: []string{"images"}, Available: true, Shared: true, Free: 35 << 30},
			{Name: "pool", Node: "b", Content: []string{"images"}, Available: true, Shared: true, Free: 35 << 30},
			{Name: "pool", Node: "c", Content: []string{"images"}, Available: true, Shared: true, Free: 35 << 30},
		},
	}
	p := &Plan{
		Actual: map[string]provider.Machine{"server-1": {Name: "server-1", Role: "server", PVENode: "a"}},
		Create: []config.Node{
			{Name: "server-2", Role: "server", CPU: 4, MemoryMB: 4096, DiskGB: 10},
			{Name: "server-3", Role: "server", CPU: 4, MemoryMB: 4096, DiskGB: 10},
			{Name: "agent-1", Role: "agent", PVENode: "b", CPU: 4, MemoryMB: 4096, DiskGB: 10},
		},
	}
	if err := place(snap, p, "pool"); err != nil {
		t.Fatal(err)
	}
	if p.Create[0].PVENode != "c" || p.Create[1].PVENode != "a" {
		t.Fatalf("unexpected placement %+v", p.Create)
	}
	p.Create = append(p.Create, config.Node{Name: "agent-2", Role: "agent", CPU: 1, MemoryMB: 1024, DiskGB: 10})
	if err := place(snap, p, "pool"); err == nil || !strings.Contains(err.Error(), "agent-2") {
		t.Fatalf("oversubscribed shared storage: %v", err)
	}
}

func TestDiffRequiresAnUnusedIPForNewMachine(t *testing.T) {
	c := &config.Cluster{Nodes: []config.Node{{Name: "replacement", Role: "server", IP: "192.0.2.201"}}}
	old := provider.Machine{Name: "old", Role: "server", IP: "192.0.2.201"}
	_, err := diff(c, []provider.Machine{old})
	if err == nil || !strings.Contains(err.Error(), "already assigned to managed VM old") {
		t.Fatalf("diff accepted duplicate assigned IP: %v", err)
	}
}
