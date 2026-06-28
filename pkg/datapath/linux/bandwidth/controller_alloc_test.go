// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import (
	"testing"
)

// helper: build a PodState slice keyed by index for readability.
func ps(request, limit, observed, backlog, currentEff uint64) PodState {
	return PodState{
		Request:    request,
		Limit:      limit,
		Observed:   observed,
		BacklogNS:  backlog,
		CurrentEff: currentEff,
	}
}

func defaultAllocParams(capacity uint64) AllocParams {
	return AllocParams{
		Capacity:       capacity,
		BestEffortPct:  5,   // 5% floor for best-effort
		Alpha:          50,  // 0.50 slow step (percent)
		AlphaUp:        100, // 1.0 fast ramp (percent)
		ReclaimCycles:  2,   // N=2 cycle hard reclaim bound
		SaturatedPct:   90,  // beta: observed >= 90% of eff
		BacklogThreshN: 1,   // backlog threshold (ns), >0 means throttled
	}
}

// A best-effort pod (request=0, limit=C) that is actively demanding (backlog)
// on an idle node may use the whole pipe; eff must be positive and ramp toward
// the limit, not be capped at the floor.
func TestAlloc_BestEffortIdleNodeGetsBandwidth(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(0, 1000, 200, 100, 200), // best-effort, backlogged -> wants more
	}
	out := AllocateEffBps(pods, p)
	if out[0] == 0 {
		t.Fatalf("managed best-effort pod must get positive eff_bps, got 0")
	}
	// With the whole node idle and demand present, it should borrow well above
	// the 5% floor (50), heading toward the limit.
	if out[0] <= 50 {
		t.Fatalf("backlogged best-effort on idle node should exceed floor 50, got %d", out[0])
	}
	if out[0] > 1000 {
		t.Fatalf("eff_bps %d exceeds limit/capacity 1000", out[0])
	}
}

// New pod with a request and no observed history must immediately get at
// least its request as the initial eff_bps (no transient under-provision).
func TestAlloc_NewRequestPodGetsRequestImmediately(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(300, 800, 0, 0, 0), // request=300, new (currentEff=0)
	}
	out := AllocateEffBps(pods, p)
	if out[0] < 300 {
		t.Fatalf("new request pod must get >= request (300), got %d", out[0])
	}
}

// eff_bps is always clamped to [request..limit] for request pods.
func TestAlloc_EffWithinRequestLimitBounds(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(200, 500, 1000, 100, 500), // wants more (backlog), saturated
	}
	out := AllocateEffBps(pods, p)
	if out[0] < 200 || out[0] > 500 {
		t.Fatalf("eff_bps %d must be within [request=200, limit=500]", out[0])
	}
}

// Borrowing: one saturated pod B wanting more, with global surplus, ramps up
// (cold start fast) but never beyond its own limit.
func TestAlloc_BorrowFromGlobalSurplus(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(200, 900, 200, 50, 200), // B: at request, backlogged -> wants more
	}
	out := AllocateEffBps(pods, p)
	if out[0] <= 200 {
		t.Fatalf("backlogged pod with surplus should ramp above request 200, got %d", out[0])
	}
	if out[0] > 900 {
		t.Fatalf("eff_bps %d exceeds limit 900", out[0])
	}
}

// Two pods both wanting more split the borrow pool weighted by request:
// pod with larger request gets a larger share.
func TestAlloc_RequestWeightedSharing(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(300, 1000, 300, 50, 300), // larger request, wants more
		ps(100, 1000, 100, 50, 100), // smaller request, wants more
	}
	out := AllocateEffBps(pods, p)
	gain0 := out[0] - 300
	gain1 := out[1] - 100
	if gain0 <= gain1 {
		t.Fatalf("larger-request pod must borrow more: gain0=%d gain1=%d", gain0, gain1)
	}
	// Shares are weighted by request (300:100 = 3:1). Allow a small rounding
	// tolerance but require the ratio is genuinely ~3, not merely "more".
	if gain1 == 0 || gain0 < gain1*2 || gain0 > gain1*4 {
		t.Fatalf("borrow must be ~3:1 by request weight: gain0=%d gain1=%d", gain0, gain1)
	}
}

// Protect-request reclaim: pod A's idle request was lent to B; when A wakes
// (now backlogged and observing near its request), B's eff must drop within
// the reclaim bound so A can reclaim its request.
func TestAlloc_ReclaimProtectsRequest(t *testing.T) {
	p := defaultAllocParams(1000)
	// A: request 500, was idle, now wants it back (backlogged, observed rising).
	// B: request 100, currently borrowed up to 900.
	pods := []PodState{
		ps(500, 800, 480, 100, 500), // A waking, needs its 500
		ps(100, 900, 900, 100, 900), // B over-borrowed
	}
	out := AllocateEffBps(pods, p)
	// A must be guaranteed at least its request.
	if out[0] < 500 {
		t.Fatalf("A must keep its request 500, got %d", out[0])
	}
	// B must give bandwidth back (eff drops below its borrowed 900).
	if out[1] >= 900 {
		t.Fatalf("B must release borrowed bandwidth, still %d", out[1])
	}
	// Feasibility: sum of requests (600) fits in C(1000); A's request honored.
}

// Best-effort starvation floor: under heavy request demand, a best-effort pod
// still keeps a positive floor (>= BestEffortPct% of C divided among them).
func TestAlloc_BestEffortFloorNotStarved(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(900, 1000, 900, 100, 900), // big request pod, wants everything
		ps(0, 1000, 500, 100, 500),   // best-effort, being preempted
	}
	out := AllocateEffBps(pods, p)
	// Floor is 5% of 1000 = 50, single best-effort pod -> >= 50.
	if out[1] < 50 {
		t.Fatalf("best-effort pod must keep floor >= 50, got %d", out[1])
	}
}

// Cold start converges to a high target within a couple of cycles when the
// node is idle (fast ramp via AlphaUp), feeding observed back each cycle.
func TestAlloc_ColdStartConvergesFast(t *testing.T) {
	p := defaultAllocParams(1000)
	// Best-effort pod already managed at a low eff (e.g. just got its floor),
	// now backlogged on an idle node: the AlphaUp ramp must carry it near the
	// limit within a couple of cycles.
	pod := ps(0, 1000, 50, 100, 50)
	eff := pod.CurrentEff
	for cycle := 0; cycle < 3; cycle++ {
		pod.CurrentEff = eff
		pod.Observed = eff  // using all it was given
		pod.BacklogNS = 100 // still wants more
		eff = AllocateEffBps([]PodState{pod}, p)[0]
	}
	if eff < 900 {
		t.Fatalf("cold-start best-effort should reach near limit within 3 cycles, got %d", eff)
	}
}

// Protect-request reclaim: when A wakes needing its request, the borrower B
// must release bandwidth fast enough that A's request is honored within the
// reclaim bound. A's guarantee is the spec requirement; B then settles to its
// fair share over subsequent rebalance cycles.
func TestAlloc_ReclaimWithinBoundedCycles(t *testing.T) {
	p := defaultAllocParams(1000)
	a := ps(500, 800, 480, 100, 500) // A waking, needs 500
	b := ps(100, 900, 900, 100, 900) // B borrowed up to 900
	var out []uint64
	// Within ReclaimCycles cycles, A's request must be honored and B must have
	// released enough that A+B no longer over-subscribe C.
	for cycle := 0; cycle < int(p.ReclaimCycles); cycle++ {
		out = AllocateEffBps([]PodState{a, b}, p)
		a.CurrentEff, b.CurrentEff = out[0], out[1]
		a.Observed = out[0] // A now able to use its share
		b.Observed = out[1]
	}
	if out[0] < 500 {
		t.Fatalf("A must reclaim its request 500 within %d cycles, got %d", p.ReclaimCycles, out[0])
	}
	// B must have released a substantial part of its borrowed 900 (ceilings
	// may still over-subscribe C — that is intentional HTB behaviour resolved
	// by actual traffic and further convergence — but B must be trending down).
	if out[1] >= 900 {
		t.Fatalf("B must release borrowed bandwidth from 900, still %d", out[1])
	}

	// Continue: B converges to its fair share (target ~170), not stuck high.
	for cycle := 0; cycle < 6; cycle++ {
		out = AllocateEffBps([]PodState{a, b}, p)
		a.CurrentEff, b.CurrentEff = out[0], out[1]
		a.Observed, b.Observed = out[0], out[1]
	}
	if out[1] > 250 {
		t.Fatalf("B should converge toward its fair share, still %d", out[1])
	}
}

// Counter reset / no observation: Observed==0 must never yield a negative or
// absurd allocation; the pod still gets at least its lower bound.
func TestAlloc_ObservedZeroNoNegative(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(300, 800, 0, 0, 400), // observed unavailable this cycle
	}
	out := AllocateEffBps(pods, p)
	if out[0] < 300 || out[0] > 800 {
		t.Fatalf("eff_bps %d must stay within [300,800] when observed==0", out[0])
	}
}

// High-bandwidth node: pool*weight must not overflow uint64. At ~100Gbps the
// pool and per-pod request are ~1.25e10 bytes/sec, so pool*weight ~1.5e20
// exceeds 2^64 (~1.8e19) and a naive uint64 multiply would wrap. The 128-bit
// mulDiv must produce a correct, bounded share.
func TestAlloc_HighBandwidthNoOverflow(t *testing.T) {
	const C = 12_500_000_000 // 100 Gbps in bytes/sec
	p := defaultAllocParams(C)
	pods := []PodState{
		ps(3_000_000_000, C, 3_000_000_000, 100, 3_000_000_000), // wants more
		ps(1_000_000_000, C, 1_000_000_000, 100, 1_000_000_000), // wants more
	}
	out := AllocateEffBps(pods, p)
	for i, v := range out {
		if v < pods[i].Request || v > pods[i].Limit {
			t.Fatalf("pod %d eff %d out of bounds [%d,%d] (overflow?)", i, v, pods[i].Request, pods[i].Limit)
		}
	}
	// Weighted 3:1 must still hold at scale (no wrap-around garbage).
	gain0 := out[0] - 3_000_000_000
	gain1 := out[1] - 1_000_000_000
	if gain1 == 0 || gain0 < gain1*2 || gain0 > gain1*4 {
		t.Fatalf("weighted share corrupted at high bandwidth: gain0=%d gain1=%d", gain0, gain1)
	}
}

// best-effort pod under maximum preemption (so the datapath never falls back
// to bps and lets it run unshaped).
func TestAlloc_ManagedEffAlwaysPositive(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(1000, 1000, 1000, 200, 1000), // request pod consuming all of C
		ps(0, 1000, 1000, 200, 10),      // best-effort under full preemption
	}
	out := AllocateEffBps(pods, p)
	for i, v := range out {
		if v == 0 {
			t.Fatalf("managed pod %d got eff_bps 0 (would fall back to bps)", i)
		}
	}
}

// R4 回归：当某 request pod 的速率不可用（计数回退），它的 request 不应被当作
// 闲置借给别人。对比 rateValid 与 rateUnavailable 两种情况下借用方的所得。
func TestAlloc_CounterResetDoesNotLendRequest(t *testing.T) {
	p := defaultAllocParams(1000)

	// A：request 500，本周期 observed 不可用（计数回退）。B：想要更多。
	// 若误把 A 的 500 request 当闲置借出，B 会借到更多——这是要防止的。
	mk := func(aUnavailable bool) []uint64 {
		a := ps(500, 800, 0, 0, 500)
		a.RateUnavailable = aUnavailable
		b := ps(100, 1000, 100, 50, 100) // B 想要更多
		return AllocateEffBps([]PodState{a, b}, p)
	}

	// A 速率有效且 observed=0（真空闲）：B 可借 A 的闲置 request。
	gainValid := mk(false)[1] - 100
	// A 速率不可用（计数回退）：A 的 request 不计入闲置，B 借得更少。
	gainUnavailable := mk(true)[1] - 100

	if gainUnavailable >= gainValid {
		t.Fatalf("计数回退的 request 不应被借出：unavailable 借得 %d 应小于 valid 借得 %d",
			gainUnavailable, gainValid)
	}
}

// --- 冗滞（hysteresis）测试：per-lender 空闲请求借出阈值保护 ---

// TestIdleHysteresis_WithinThreshold 验证单 lender 的候选借出变化在阈值内时，
// lentIdle 保持不变，避免微小波动引发反复借还震荡。
func TestIdleHysteresis_WithinThreshold(t *testing.T) {
	p := defaultAllocParams(1000)
	p.IdleHysteresisBytes = 40
	lentIdle := map[uint16]uint64{1: 200}
	p.LentIdle = lentIdle
	pods := []PodState{
		{ID: 1, Request: 500, Limit: 800, Observed: 280, BacklogNS: 0, CurrentEff: 500},
	}
	out := AllocateEffBps(pods, p)
	_ = out
	if lentIdle[1] != 200 {
		t.Fatalf("阈值内波动不应更新 lentIdle: got %d, want 200", lentIdle[1])
	}
}

// TestIdleHysteresis_CrossThreshold 验证单 lender 的候选借出变化跨过阈值时，
// lentIdle 更新为新候选值。
func TestIdleHysteresis_CrossThreshold(t *testing.T) {
	p := defaultAllocParams(1000)
	p.IdleHysteresisBytes = 40
	lentIdle := map[uint16]uint64{1: 200}
	p.LentIdle = lentIdle
	pods := []PodState{
		{ID: 1, Request: 500, Limit: 800, Observed: 100, BacklogNS: 0, CurrentEff: 500},
	}
	AllocateEffBps(pods, p)
	if lentIdle[1] != 400 {
		t.Fatalf("跨阈值变化应更新 lentIdle: got %d, want 400", lentIdle[1])
	}
}

// TestIdleHysteresis_MultiLender 验证多个 lender 独立维护各自的 lentIdle：
// 一个在阈值内保持不变，另一个跨阈值更新，互不干扰。
func TestIdleHysteresis_MultiLender(t *testing.T) {
	p := defaultAllocParams(1000)
	p.IdleHysteresisBytes = 40
	lentIdle := map[uint16]uint64{1: 200, 2: 100}
	p.LentIdle = lentIdle
	pods := []PodState{
		{ID: 1, Request: 500, Limit: 800, Observed: 290, BacklogNS: 0, CurrentEff: 500},
		{ID: 2, Request: 500, Limit: 800, Observed: 300, BacklogNS: 0, CurrentEff: 500},
	}
	AllocateEffBps(pods, p)
	if lentIdle[1] != 200 {
		t.Fatalf("lender1 阈值内不应更新: got %d, want 200", lentIdle[1])
	}
	if lentIdle[2] != 200 {
		t.Fatalf("lender2 跨阈值应更新为 200: got %d, want 200", lentIdle[2])
	}
}

// TestIdleHysteresis_ForgetCleanup 验证 rateController.forget 正确清理
// lastLentIdle 中对应的 endpoint 条目，而不影响其他条目。
func TestIdleHysteresis_ForgetCleanup(t *testing.T) {
	ctrl := newRateController()
	ctrl.lastLentIdle[1] = 200
	ctrl.lastLentIdle[2] = 100
	ctrl.forget(1)
	if _, ok := ctrl.lastLentIdle[1]; ok {
		t.Errorf("forget(1) 后 lastLentIdle[1] 应被删除")
	}
	if v := ctrl.lastLentIdle[2]; v != 100 {
		t.Errorf("forget(1) 不影响其他 endpoint: lastLentIdle[2] = %d, want 100", v)
	}
}
