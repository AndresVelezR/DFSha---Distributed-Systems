package main

import "testing"

var defaultSizing = BlockSizing{Min: 8 * megabyte, Max: 64 * megabyte, BlocksPerNode: 4}

func TestChooseBlockSize(t *testing.T) {
	cases := []struct {
		name  string
		size  int64
		nodes int
		want  int64
	}{
		{"small file uses the minimum", 1 * megabyte, 3, 8 * megabyte},
		{"empty file uses the minimum", 0, 3, 8 * megabyte},
		{"1 GB with 3 nodes uses the maximum", 1024 * megabyte, 3, 64 * megabyte},
		{"rounds down to a power of two", 300 * megabyte, 3, 16 * megabyte}, // 300/12 = 25 MB -> 16 MB
		{"no nodes uses the minimum", 1024 * megabyte, 0, 8 * megabyte},
	}
	for _, c := range cases {
		if got := chooseBlockSize(c.size, c.nodes, defaultSizing); got != c.want {
			t.Errorf("%s: chooseBlockSize(%d, %d) = %d, expected %d", c.name, c.size, c.nodes, got, c.want)
		}
	}
}

func TestNumberOfBlocks(t *testing.T) {
	cases := []struct {
		size, blockSize int64
		want            int
	}{
		{0, 8, 1},
		{1, 8, 1},
		{8, 8, 1},
		{9, 8, 2},
		{20000000, 8 * megabyte, 3},
	}
	for _, c := range cases {
		if got := numberOfBlocks(c.size, c.blockSize); got != c.want {
			t.Errorf("numberOfBlocks(%d, %d) = %d, expected %d", c.size, c.blockSize, got, c.want)
		}
	}
}

func TestCopiesPerBlock(t *testing.T) {
	cases := []struct {
		name                          string
		configured, registered, alive int
		wantTarget, wantCopies        int
	}{
		{"regular 3-node cluster", 2, 3, 3, 2, 2},
		{"3 registered, 1 down: stores the 2 it can", 2, 3, 2, 2, 2},
		{"3 registered, 2 down: stores 1 and runs degraded", 2, 3, 1, 2, 1},
		{"2-node cluster: N-1 caps it at 1", 2, 2, 2, 1, 1},
		{"factor equal to N is trimmed to N-1", 3, 3, 3, 2, 2},
		{"large cluster keeps the configured factor", 3, 10, 10, 3, 3},
		{"single node stores 1 copy", 2, 1, 1, 1, 1},
	}
	for _, c := range cases {
		target, copies := copiesPerBlock(c.configured, c.registered, c.alive)
		if target != c.wantTarget || copies != c.wantCopies {
			t.Errorf("%s: copiesPerBlock(%d, %d, %d) = (%d, %d), expected (%d, %d)",
				c.name, c.configured, c.registered, c.alive, target, copies, c.wantTarget, c.wantCopies)
		}
	}
}

func TestBlockSizes(t *testing.T) {
	got := blockSizes(20, 8)
	if len(got) != 3 || got[0] != 8 || got[1] != 8 || got[2] != 4 {
		t.Errorf("blockSizes(20, 8) = %v, expected [8 8 4]", got)
	}
	if empty := blockSizes(0, 8); len(empty) != 1 || empty[0] != 0 {
		t.Errorf("an empty file must have one 0-byte block, got %v", empty)
	}
}

func equalSizes(n int, size int64) []int64 {
	sizes := make([]int64, n)
	for i := range sizes {
		sizes[i] = size
	}
	return sizes
}

func TestPlaceBlocksUsesDistinctNodesAndBalances(t *testing.T) {
	nodes := []*NodeInfo{
		{NodeID: "dn-01", Capacity: 1000 * megabyte},
		{NodeID: "dn-02", Capacity: 1000 * megabyte},
		{NodeID: "dn-03", Capacity: 1000 * megabyte},
	}
	plans, ok := placeBlocks(nodes, equalSizes(6, 8*megabyte), 2, 0.9)
	if !ok {
		t.Fatal("the plan should fit")
	}

	perNode := map[string]int{}
	for _, p := range plans {
		if len(p.Targets) != 2 {
			t.Fatalf("block %d: %d targets, expected 2", p.Index, len(p.Targets))
		}
		if p.Targets[0].Node == p.Targets[1].Node {
			t.Errorf("block %d: both copies landed on %s", p.Index, p.Targets[0].Node)
		}
		for _, target := range p.Targets {
			perNode[target.Node]++
		}
	}
	// 6 blocks x 2 copies = 12 copies across 3 equal nodes: 4 per node.
	for id, count := range perNode {
		if count != 4 {
			t.Errorf("%s received %d copies, expected 4 (even spread)", id, count)
		}
	}
}

func TestPlaceBlocksPrefersEmptierNode(t *testing.T) {
	nodes := []*NodeInfo{
		{NodeID: "dn-01", Capacity: 100, Used: 80},
		{NodeID: "dn-02", Capacity: 100, Used: 10},
		{NodeID: "dn-03", Capacity: 100, Used: 50},
	}
	plans, _ := placeBlocks(nodes, []int64{1}, 1, 0.9)
	if got := plans[0].Targets[0].Node; got != "dn-02" {
		t.Errorf("block went to %s, expected the emptiest node dn-02", got)
	}
}

func TestPlaceBlocksRespectsFullThreshold(t *testing.T) {
	nodes := []*NodeInfo{
		{NodeID: "dn-01", Capacity: 100, Used: 60},
		{NodeID: "dn-02", Capacity: 100, Used: 40},
	}
	// With a 90 % threshold, dn-01 accepts 30 and dn-02 accepts 50.
	if _, ok := placeBlocks(nodes, []int64{30}, 2, 0.9); !ok {
		t.Error("30 bytes with 2 copies should fit")
	}
	if _, ok := placeBlocks(nodes, []int64{31}, 2, 0.9); ok {
		t.Error("31 bytes with 2 copies exceed dn-01's threshold and should not fit")
	}
}
