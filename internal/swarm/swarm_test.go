package swarm

import "testing"

func TestMaxComputersForRAMMatchesKarpatPlans(t *testing.T) {
	cases := []struct {
		ramMB int
		want  int
	}{
		{1950, 1},  // K0 (2 GB) -> 1 computer
		{3915, 2},  // K1 (4 GB) -> 2 computers
		{7900, 4},  // K2 (8 GB) -> 4 computers
		{15900, 8}, // K3 (16 GB) -> 8 computers
		{32000, 16},
	}
	for _, c := range cases {
		if got := MaxComputersForRAM(c.ramMB); got != c.want {
			t.Errorf("MaxComputersForRAM(%d) = %d, want %d", c.ramMB, got, c.want)
		}
	}
}
