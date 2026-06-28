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

// TestLastLentIdle_Init 验证 newRateController 正确初始化 lastLentIdle map。
func TestLastLentIdle_Init(t *testing.T) {
	ctrl := newRateController()
	if ctrl.lastLentIdle == nil {
		t.Fatal("lastLentIdle map must be initialized by newRateController")
	}
	// 写入验证：map 可用。
	ctrl.lastLentIdle[42] = 100
	if ctrl.lastLentIdle[42] != 100 {
		t.Fatalf("lastLentIdle map must be writable: got %d", ctrl.lastLentIdle[42])
	}
}

// TestLastLentIdle_Forget 验证 forget 同时清理 prevBytes 和 lastLentIdle。
func TestLastLentIdle_Forget(t *testing.T) {
	ctrl := newRateController()
	ctrl.prevBytes[1] = 100
	ctrl.lastLentIdle[1] = 200
	ctrl.forget(1)
	if _, ok := ctrl.prevBytes[1]; ok {
		t.Fatal("forget must delete from prevBytes")
	}
	if _, ok := ctrl.lastLentIdle[1]; ok {
		t.Fatal("forget must delete from lastLentIdle")
	}
}

// TestEffectiveLimit 验证未配 limit（bps==0）时 limit 视为节点容量 C，
// 已配 limit 时原样返回。对应 spec「pod 仅配置 request 未配置 limit」场景。
func TestEffectiveLimit(t *testing.T) {
	const capacity = 1_000_000
	if got := effectiveLimit(0, capacity); got != capacity {
		t.Errorf("effectiveLimit(0, C) = %d, want %d (未配 limit 视为 C)", got, capacity)
	}
	if got := effectiveLimit(800, capacity); got != 800 {
		t.Errorf("effectiveLimit(800, C) = %d, want 800 (已配 limit 原样)", got)
	}
}

// TestAlloc_RequestWithoutLimitHonoredAtCapacity 验证配了 request 但未配 limit
// （limit 经 effectiveLimit 设为 C）的 pod，其 eff_bps 不被 clamp 到 0，而能
// 拿到至少 request 的保证。这是 limit==0 边界与 request 通路的联合验收。
func TestAlloc_RequestWithoutLimitHonoredAtCapacity(t *testing.T) {
	const capacity = 1_000_000
	pods := []PodState{
		{Request: 300_000, Limit: effectiveLimit(0, capacity), Observed: 0, BacklogNS: 2_000_000, CurrentEff: 0},
	}
	pr := AllocParams{
		Capacity: capacity, BestEffortPct: 5, Alpha: 50, AlphaUp: 100,
		ReclaimCycles: 2, SaturatedPct: 90, BacklogThreshN: 1_000_000,
	}
	out := AllocateEffBps(pods, pr)
	if out[0] < 300_000 {
		t.Fatalf("配 request 不配 limit 的 pod 应至少拿到 request 300000，got %d", out[0])
	}
	if out[0] > capacity {
		t.Fatalf("eff_bps %d 不应超过 capacity %d", out[0], capacity)
	}
}

// TestWantsMore_BacklogThreshold 验证 backlog 阈值作为主信号生效：
// backlog 低于阈值不触发，高于阈值触发想要更多。
func TestWantsMore_BacklogThreshold(t *testing.T) {
	pr := AllocParams{BacklogThreshN: 1_000_000, SaturatedPct: 90}
	below := PodState{BacklogNS: 500_000, CurrentEff: 1000, Observed: 0}
	if below.wantsMore(pr) {
		t.Errorf("backlog 500000 < 阈值 1000000，不应判定想要更多")
	}
	above := PodState{BacklogNS: 1_500_000, CurrentEff: 1000, Observed: 0}
	if !above.wantsMore(pr) {
		t.Errorf("backlog 1500000 > 阈值 1000000，应判定想要更多")
	}
}
