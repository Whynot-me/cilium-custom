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
		BestEffortPct:  5,                 // 5% floor for best-effort
		Alpha:          50,                // 0.50 slow step (percent)
		AlphaUp:        100,               // 1.0 fast ramp (percent)
		ReclaimCycles:  2,                 // N=2 cycle hard reclaim bound
		SaturatedPct:   90,                // beta: observed >= 90% of eff
		BacklogThreshN: 1,                 // backlog threshold (ns), >0 means throttled
	}
}

// A best-effort pod (request=0, limit=C) on an idle node may use the whole
// pipe; eff must be positive (managed pods are never written 0).
func TestAlloc_BestEffortIdleNodeGetsBandwidth(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(0, 1000, 0, 0, 0), // best-effort, no history (new pod)
	}
	out := AllocateEffBps(pods, p)
	if out[0] == 0 {
		t.Fatalf("managed best-effort pod must get positive eff_bps, got 0")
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
// node is idle (fast ramp), feeding observed back each cycle.
func TestAlloc_ColdStartConvergesFast(t *testing.T) {
	p := defaultAllocParams(1000)
	// Single best-effort pod waking up on an idle node, wants the whole pipe.
	pod := ps(0, 1000, 0, 100, 0)
	eff := AllocateEffBps([]PodState{pod}, p)[0]
	// Within 2 cycles eff should reach (near) the limit.
	for cycle := 0; cycle < 2; cycle++ {
		pod.CurrentEff = eff
		pod.Observed = eff      // using all it was given
		pod.BacklogNS = 100     // still wants more
		eff = AllocateEffBps([]PodState{pod}, p)[0]
	}
	if eff < 900 {
		t.Fatalf("cold-start best-effort should reach near limit within 2 cycles, got %d", eff)
	}
}

// Protect-request reclaim completes within ReclaimCycles cycles: B's eff is
// driven down so A's request fits, within N cycles.
func TestAlloc_ReclaimWithinBoundedCycles(t *testing.T) {
	p := defaultAllocParams(1000)
	a := ps(500, 800, 480, 100, 500) // A waking, needs 500
	b := ps(100, 900, 900, 100, 900) // B borrowed up to 900
	var out []uint64
	for cycle := 0; cycle < int(p.ReclaimCycles)+1; cycle++ {
		out = AllocateEffBps([]PodState{a, b}, p)
		a.CurrentEff, b.CurrentEff = out[0], out[1]
	}
	// After the reclaim window, A keeps its request and total no longer
	// over-subscribes C beyond the bounded window.
	if out[0] < 500 {
		t.Fatalf("A must reclaim its request 500 within bound, got %d", out[0])
	}
	// B has been reduced toward leaving room for A's request.
	if out[1] > 600 {
		t.Fatalf("B should be reclaimed substantially within %d cycles, got %d", p.ReclaimCycles, out[1])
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

// Every managed pod always receives a strictly positive eff_bps, even a
// best-effort pod under maximum preemption (so the datapath never falls back
// to bps and lets it run unshaped).
func TestAlloc_ManagedEffAlwaysPositive(t *testing.T) {
	p := defaultAllocParams(1000)
	pods := []PodState{
		ps(1000, 1000, 1000, 200, 1000), // request pod consuming all of C
		ps(0, 1000, 1000, 200, 10),       // best-effort under full preemption
	}
	out := AllocateEffBps(pods, p)
	for i, v := range out {
		if v == 0 {
			t.Fatalf("managed pod %d got eff_bps 0 (would fall back to bps)", i)
		}
	}
}

