// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import "testing"

// cycleSample 模拟一个 endpoint 在 map 中的观测输入。
type cycleSample struct {
	epID      uint16
	request   uint64
	limit     uint64
	sentBytes uint64
	backlogNS uint64
	currEff   uint64
}

// TestRunControlCycle_ProducesEffBps 验证一个完整控制周期：
// 给定 map 中的 sent_bytes 与上一周期记录，算出每 pod 的 eff_bps，
// 且对计数回退的 pod 标记速率不可用（不产生异常分配）。
func TestRunControlCycle_ProducesEffBps(t *testing.T) {
	ctrl := newRateController()
	// 预置上一周期累计字节。
	ctrl.prevBytes[1] = 0
	ctrl.prevBytes[2] = 5_000_000 // 该 pod 下面会"回退"

	samples := []cycleSample{
		{epID: 1, request: 0, limit: 1000, sentBytes: 200, backlogNS: 100, currEff: 200},  // best-effort 想要更多
		{epID: 2, request: 300, limit: 800, sentBytes: 1_000, backlogNS: 0, currEff: 400}, // 计数回退(cur<prev)
	}

	p := AllocParams{
		Capacity: 1000, BestEffortPct: 5, Alpha: 50, AlphaUp: 100,
		ReclaimCycles: 2, SaturatedPct: 90, BacklogThreshN: 1,
	}
	out := ctrl.runCycle(samplesToInput(samples), p, 1000)

	if len(out) != 2 {
		t.Fatalf("应为每个 pod 产出 eff_bps, got %d", len(out))
	}
	// 受管 pod 的 eff 必须恒正。
	for ep, eff := range out {
		if eff == 0 {
			t.Fatalf("ep %d eff 为 0（数据面会误回退 bps）", ep)
		}
	}
	// prevBytes 必须被更新为本周期值，供下周期求差。
	if ctrl.prevBytes[1] != 200 {
		t.Fatalf("prevBytes[1] = %d, want 200", ctrl.prevBytes[1])
	}
	if ctrl.prevBytes[2] != 1_000 {
		t.Fatalf("prevBytes[2] = %d, want 1000", ctrl.prevBytes[2])
	}
}

// samplesToInput 把测试样本转成 runCycle 输入。
func samplesToInput(ss []cycleSample) []cycleInput {
	out := make([]cycleInput, len(ss))
	for i, s := range ss {
		out[i] = cycleInput{
			epID: s.epID, request: s.request, limit: s.limit,
			sentBytes: s.sentBytes, backlogNS: s.backlogNS, currentEff: s.currEff,
		}
	}
	return out
}
