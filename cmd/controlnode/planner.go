package main

import (
	"math/bits"
	"sort"
)

// This file holds the partitioning and placement decisions. They are pure
// functions: they touch neither HTTP nor the Server state, so they can be
// tested in isolation.

// chooseBlockSize applies the Milestone 1 formula [N3]:
// B = clamp(Min, fileSize / (BlocksPerNode · nodeCount), Max),
// rounded down to a power of two.
func chooseBlockSize(fileSize int64, nodeCount int, sizing BlockSizing) int64 {
	if fileSize <= 0 || nodeCount <= 0 {
		return sizing.Min
	}
	proposed := fileSize / (sizing.BlocksPerNode * int64(nodeCount))
	if proposed < sizing.Min {
		return sizing.Min
	}
	if proposed > sizing.Max {
		return sizing.Max
	}
	powerOfTwo := int64(1) << (63 - bits.LeadingZeros64(uint64(proposed)))
	return max(powerOfTwo, sizing.Min)
}

// numberOfBlocks is how many blocks of blockSize are needed for size bytes.
// An empty file takes one empty block so it still has metadata.
func numberOfBlocks(size, blockSize int64) int {
	if size == 0 {
		return 1
	}
	return int((size + blockSize - 1) / blockSize)
}

// blockSizes returns the size of each block: all are blockSize except the
// last one, which holds the remainder.
func blockSizes(size, blockSize int64) []int64 {
	sizes := make([]int64, numberOfBlocks(size, blockSize))
	for i := range sizes {
		sizes[i] = min(blockSize, size-int64(i)*blockSize)
	}
	return sizes
}

// copiesPerBlock decides how many copies each block gets, per Milestone 1 [N4]:
//   - target: the configured factor, but never more than registered-1 (N-1),
//     so there is always a DataNode where a lost copy can be rebuilt.
//   - copies: the copies that can actually be stored now. If fewer DataNodes
//     are alive than target, it stores as many as possible instead of
//     rejecting the write ("What happens when a node is removed").
//
// It never returns fewer than 1 copy while at least one node is alive.
func copiesPerBlock(configured, registered, alive int) (target, copies int) {
	target = min(configured, registered-1)
	target = max(target, 1)
	copies = min(target, alive)
	return target, copies
}

// placeBlocks assigns targets to each block using the greedy heuristic from
// Milestone 1 [N5]: each copy goes to the DataNode with the lowest relative
// usage that still stays below fullThreshold after receiving it.
//
// Usage is updated while the plan is built ("virtual load") so the blocks of
// a single upload do not all land on the same nodes. Copies of the same block
// always go to different DataNodes, and ties are broken by node_id so the plan
// is reproducible.
//
// It returns false if any block cannot get all its copies: the file does not
// fit and is rejected before the upload starts.
func placeBlocks(nodes []*NodeInfo, sizes []int64, copies int, fullThreshold float64) ([]BlockPlan, bool) {
	used := make(map[string]int64, len(nodes))
	for _, n := range nodes {
		used[n.NodeID] = n.Used
	}
	occupancy := func(n *NodeInfo) float64 {
		return float64(used[n.NodeID]) / float64(max(n.Capacity, 1))
	}

	plans := make([]BlockPlan, len(sizes))
	for i, size := range sizes {
		candidates := append([]*NodeInfo(nil), nodes...)
		sort.Slice(candidates, func(a, b int) bool {
			oa, ob := occupancy(candidates[a]), occupancy(candidates[b])
			if oa != ob {
				return oa < ob
			}
			return candidates[a].NodeID < candidates[b].NodeID
		})
		targets := make([]Target, 0, copies)
		for _, n := range candidates {
			if float64(used[n.NodeID]+size) > float64(n.Capacity)*fullThreshold {
				continue
			}
			targets = append(targets, Target{Node: n.NodeID, URL: n.URL})
			used[n.NodeID] += size
			if len(targets) == copies {
				break
			}
		}
		if len(targets) < copies {
			return nil, false
		}
		plans[i] = BlockPlan{Index: i, Targets: targets}
	}
	return plans, true
}
