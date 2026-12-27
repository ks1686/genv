package adapter

import (
	"slices"
	"testing"
)

func TestIndexRefresher_PlanRefresh_argv(t *testing.T) {
	tests := []struct {
		mgr  Adapter
		want []string
	}{
		{Brew{}, []string{"brew", "update"}},
		{Linuxbrew{}, []string{"brew", "update"}},
		{Apt{}, []string{"sudo", "apt-get", "update"}},
		{Dnf{}, []string{"sudo", "dnf", "makecache"}},
		{Apk{}, []string{"sudo", "apk", "update"}},
		{Scoop{}, []string{"scoop", "update"}},
		{Winget{}, []string{"winget", "source", "update"}},
	}
	for _, tc := range tests {
		t.Run(tc.mgr.Name(), func(t *testing.T) {
			refresher, ok := tc.mgr.(IndexRefresher)
			if !ok {
				t.Fatalf("%s does not implement IndexRefresher", tc.mgr.Name())
			}
			got := refresher.PlanRefresh()
			if !slices.Equal(got, tc.want) {
				t.Fatalf("PlanRefresh() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIndexRefresher_liveRegistryManagersOmitRefresh(t *testing.T) {
	// Live registries already talk to the remote on ListOutdated. A separate
	// index fetch would be wasted work and is not in the issue table.
	live := []Adapter{
		Mas{}, Bun{}, Npm{}, Pnpm{}, Yarn{}, Uv{}, Pipx{}, PipUser{}, Cargo{}, Volta{},
		Choco{}, Snap{}, Vscode{},
	}
	for _, mgr := range live {
		t.Run(mgr.Name(), func(t *testing.T) {
			if _, ok := mgr.(IndexRefresher); ok {
				t.Fatalf("%s implements IndexRefresher; live-registry managers must omit it", mgr.Name())
			}
		})
	}
}

// Arch supports no partial upgrades: nothing may refresh the pacman database
// without upgrading the whole system.
func TestArchManagers_noPartialUpgrade(t *testing.T) {
	full := []string{"sudo", "pacman", "-Syu"}
	for _, mgr := range []Adapter{Pacman{}, Paru{}, Yay{}} {
		if _, ok := mgr.(IndexRefresher); ok {
			t.Errorf("%s refreshes the database on its own", mgr.Name())
		}
		first := mgr.(FullSyncUpgrader).PlanFullSync()
		if first == nil {
			first = mgr.PlanUpgrade("git")
		}
		if len(first) < 3 || !slices.Equal(first[:3], full) {
			t.Errorf("%s starts with %v, want a full upgrade", mgr.Name(), first)
		}
		if batch := mgr.(BatchUpgrader).PlanUpgradeBatch([]string{"git", "jq"}); slices.Contains(batch, "-Sy") || !slices.Contains(batch, "--needed") {
			t.Errorf("%s batch %v", mgr.Name(), batch)
		}
	}
}
