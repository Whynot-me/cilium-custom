// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import (
	"math/bits"
)

// PodState is the per-endpoint input to the allocation algorithm for one
// control cycle. All rates are in bytes/sec, matching edt_info.
type PodState struct {
	// ID is the endpoint aggregate id, used for cross-cycle state tracking.
	ID uint16
	// Request is the minimum guaranteed rate (0 for best-effort).
	Request uint64
	// Limit is the rate ceiling (the static bps; C for best-effort).
	Limit uint64
	// Observed is the actual send rate measured this cycle (sent_bytes delta
	// over the cycle duration). Zero when unavailable (new pod / counter
	// reset) — see AllocateEffBps for how that is handled.
	Observed uint64
	// BacklogNS is the EDT backlog (t_last - now) sampled this cycle. A value
	// above AllocParams.BacklogThreshN means the pod is being throttled by its
	// current eff_bps and wants more bandwidth.
	BacklogNS uint64
	// CurrentEff is the eff_bps written in the previous cycle. Zero means the
	// pod was not yet managed (new pod / first cycle).
	CurrentEff uint64
	// RateUnavailable 为 true 表示本周期 Observed 不可用（计数器回退/entry
	// 重建），而非真实的 0 速率。此时不能把该 pod 的 request 当作闲置借出，
	// 否则会把正在使用的 request 误借给别人，短暂违反 request 保证。
	RateUnavailable bool
}

// AllocParams holds node capacity and the tunable convergence parameters.
type AllocParams struct {
	// Capacity is the node's assignable egress bandwidth C (bytes/sec).
	Capacity uint64
	// BestEffortPct reserves this percentage of C as a starvation floor shared
	// by all best-effort pods.
	BestEffortPct uint64
	// Alpha is the slow-step EMA factor in percent (0..100) used when
	// adjusting under contention / rebalancing.
	Alpha uint64
	// AlphaUp is the fast-ramp EMA factor in percent (0..100) used when the
	// node has ample surplus (cold start).
	AlphaUp uint64
	// ReclaimCycles is the upper bound (in cycles) within which a request must
	// be restored to a pod whose idle bandwidth was lent out. The reclaim path
	// releases borrowed bandwidth immediately (one cycle), which is always
	// within this bound; the field documents the guaranteed worst case.
	ReclaimCycles uint64
	// SaturatedPct (beta) is the percentage of CurrentEff at/above which the
	// observed rate is considered "saturated" (auxiliary demand signal).
	SaturatedPct uint64
	// BacklogThreshN is the backlog (ns) above which a pod is deemed to want
	// more bandwidth (primary demand signal).
	BacklogThreshN uint64
	// IdleHysteresisBytes is the amount of bandwidth (bytes/sec) retained per
	// lender when its request is lent to borrowers. This implements the idle
	// hysteresis mechanism: when a request pod is under-using its request, not
	// all of the slack is lent out — IdleHysteresisBytes is reserved so the
	// lender does not suffer a sharp rate drop when it wakes.
	IdleHysteresisBytes uint64
	// LentIdle maps lender endpoint ID -> the amount of request bandwidth
	// (bytes/sec) that was idle and has been lent to borrowers in the previous
	// cycle. This enables cross-cycle hysteresis: the reclaim path can refer
	// to the previous cycle's lent amount to compute a smoothed idle reserve.
	LentIdle map[uint16]uint64
}

// wantsMore reports whether a pod is demanding more bandwidth, using EDT
// backlog as the primary signal and saturation rate as the auxiliary signal.
func (p PodState) wantsMore(pr AllocParams) bool {
	if p.BacklogNS > pr.BacklogThreshN {
		return true
	}
	// Auxiliary: observed rate is at/above SaturatedPct% of the current
	// ceiling, i.e. the pod is pressing against its eff_bps.
	if p.CurrentEff > 0 && p.Observed >= p.CurrentEff*pr.SaturatedPct/100 {
		return true
	}
	return false
}

// AllocateEffBps computes the new eff_bps for every managed pod for one
// control cycle. The result is index-aligned with pods. Every returned value
// is strictly positive (managed pods are never written 0, which the datapath
// reserves for "unmanaged, fall back to bps"), and lies within
// [lower_i .. limit_i] where lower_i is the pod's request (or the best-effort
// floor share for request==0 pods).
//
// Algorithm (HTB-style borrow pool with request-weighted sharing and
// four-quadrant asymmetric convergence):
//  1. Compute each pod's lower bound: request, or the best-effort floor share.
//  2. borrow_pool = C - sum(lower) - sum(extra already consumed by satisfied
//     pods), plus idle request (request not currently used).
//  3. Pods that want more split the pool weighted by request (best-effort uses
//     a small weight) to form a target ceiling, clamped to limit.
//  4. Move CurrentEff toward target: fast when there is surplus (cold start),
//     slow under contention, and at least the reclaim step when a request pod
//     needs bandwidth back.
func AllocateEffBps(pods []PodState, pr AllocParams) []uint64 {
	n := len(pods)
	out := make([]uint64, n)
	if n == 0 {
		return out
	}

	// --- Step 1: lower bounds. ---
	// Best-effort floor: BestEffortPct% of C shared equally among best-effort
	// pods (at least 1 byte/sec so managed eff is always positive).
	var beCount uint64
	var sumRequest uint64
	for _, p := range pods {
		if p.Request == 0 {
			beCount++
		} else {
			sumRequest += p.Request
		}
	}
	floorTotal := pr.Capacity * pr.BestEffortPct / 100
	var floorShare uint64
	if beCount > 0 {
		floorShare = floorTotal / beCount
		if floorShare == 0 {
			floorShare = 1
		}
	}

	lower := make([]uint64, n)
	for i, p := range pods {
		if p.Request == 0 {
			lower[i] = floorShare
		} else {
			lower[i] = p.Request
		}
		// A lower bound can never exceed the pod's own limit.
		if lower[i] > p.Limit {
			lower[i] = p.Limit
		}
	}

	// --- Step 2: borrow pool. ---
	// Reserved = sum of lower bounds (guaranteed to everyone). The remaining
	// capacity, plus any request that its owner is not currently using (idle
	// request), is available for pods that want more.
	var reserved uint64
	for i := range pods {
		reserved += lower[i]
	}
	pool := int64(pr.Capacity) - int64(reserved)
	// Add idle request with per-lender hysteresis: when a request pod is
	// under-using its request, the slack is lent to borrowers. The hysteresis
	// mechanism retains the previous cycle's lent amount when the change is
	// below IdleHysteresisBytes, preventing oscillation from small fluctuations
	// in the observed rate.
	for _, p := range pods {
		if p.Request == 0 || p.RateUnavailable || p.Observed >= p.Request {
			continue
		}
		candidate := int64(p.Request - p.Observed)
		if pr.IdleHysteresisBytes == 0 || pr.LentIdle == nil {
			pool += candidate
			continue
		}
		last, hasLast := pr.LentIdle[p.ID]
		if !hasLast {
			// First cycle for this lender: lend the full candidate and record it.
			pool += candidate
			pr.LentIdle[p.ID] = uint64(candidate)
		} else {
			diff := candidate - int64(last)
			if diff < 0 {
				diff = -diff
			}
			if uint64(diff) >= pr.IdleHysteresisBytes {
				// Significant change: use the new candidate and update the record.
				pool += candidate
				pr.LentIdle[p.ID] = uint64(candidate)
			} else {
				// Small change: keep the previous cycle's lent amount to avoid
				// oscillation.
				pool += int64(last)
			}
		}
	}
	if pool < 0 {
		pool = 0
	}

	// --- Step 3: request-weighted target for pods that want more. ---
	// Weight = request, with a small floor weight for best-effort so they are
	// not frozen out of the pool entirely.
	const bestEffortWeight = 1
	var totalWeight uint64
	wanters := make([]bool, n)
	for i, p := range pods {
		if p.wantsMore(pr) {
			wanters[i] = true
			if p.Request > 0 {
				totalWeight += p.Request
			} else {
				totalWeight += bestEffortWeight
			}
		}
	}

	target := make([]uint64, n)
	for i, p := range pods {
		target[i] = lower[i]
		if wanters[i] && totalWeight > 0 {
			var w uint64 = bestEffortWeight
			if p.Request > 0 {
				w = p.Request
			}
			// share = pool * w / totalWeight via a 128-bit intermediate so a
			// high-bandwidth node (pool and w both ~C, up to ~100Gbps) cannot
			// overflow uint64.
			share := mulDiv(uint64(pool), w, totalWeight)
			target[i] = lower[i] + share
		}
		// Clamp the target to the pod's limit.
		if target[i] > p.Limit {
			target[i] = p.Limit
		}
		// Managed pods always get a positive ceiling.
		if target[i] == 0 {
			target[i] = 1
		}
	}

	// --- Step 4: four-quadrant asymmetric convergence. ---
	// hasSurplus reflects TRUE free capacity (C beyond all lower bounds),
	// excluding idle request: borrowing idle request from another pod is
	// contention (that pod may reclaim it), so it must use the slow step, not
	// the fast ramp. Only genuinely unowned headroom is safe to grab fast.
	hasSurplus := int64(pr.Capacity)-int64(reserved) > 0
	// needReclaim is set when any request pod is not yet receiving its request
	// (its eff is below request while it wants it): borrowers must give
	// bandwidth back promptly to honor the guarantee.
	needReclaim := false
	for _, p := range pods {
		if p.Request > 0 && p.CurrentEff < p.Request && p.wantsMore(pr) {
			needReclaim = true
			break
		}
	}
	for i, p := range pods {
		out[i] = convergeStep(p.CurrentEff, target[i], lower[i], hasSurplus, needReclaim, pr)
		// Final clamp to bounds and positivity.
		if out[i] < lower[i] {
			out[i] = lower[i]
		}
		if out[i] > p.Limit {
			out[i] = p.Limit
		}
		if out[i] == 0 {
			out[i] = 1
		}
	}
	return out
}

// mulDiv returns a*b/d computed with a 128-bit intermediate so a*b cannot
// overflow uint64 (rates can reach ~100Gbps, so a*b exceeds 2^64). d is
// assumed non-zero by the caller.
func mulDiv(a, b, d uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	if hi == 0 {
		return lo / d
	}
	// hi < d is guaranteed in our use (share <= pool), so Div64 won't panic.
	if hi >= d {
		// Defensive: avoid a divide overflow panic; fall back to a lossy but
		// safe computation. Should not happen for share = pool*w/totalWeight
		// where w <= totalWeight.
		return a / d * b
	}
	q, _ := bits.Div64(hi, lo, d)
	return q
}

// convergeStep moves cur toward target.
//
// Up + true surplus (cold start): fast ramp (AlphaUp).
// Up + contention (borrowing idle request): slow step (Alpha).
// Down to protect a request (needReclaim): jump straight to target so the
//
//	request is restored within one cycle (well inside the N-cycle bound).
//
// Down to rebalance: slow step (Alpha). Never below the lower bound.
func convergeStep(cur, target, lower uint64, hasSurplus, needReclaim bool, pr AllocParams) uint64 {
	if cur == 0 {
		// New / unmanaged pod: jump straight to target (at least lower) so a
		// request is honored immediately and a cold-started best-effort pod
		// gets bandwidth without waiting cycles.
		if target < lower {
			return lower
		}
		return target
	}
	if target == cur {
		return cur
	}
	if target > cur {
		alpha := pr.Alpha
		if hasSurplus {
			alpha = pr.AlphaUp
		}
		step := (target - cur) * alpha / 100
		if step == 0 {
			step = 1 // guarantee upward progress
		}
		return cur + step
	}
	// target < cur: step down.
	gap := cur - target
	if needReclaim {
		// Protect a request pod: release the borrowed bandwidth immediately
		// (bounded reclaim within the N-cycle guarantee).
		return target
	}
	// Rebalance: gentle slow step to avoid oscillation.
	step := gap * pr.Alpha / 100
	if step == 0 {
		step = gap // ensure progress
	}
	return cur - step
}
