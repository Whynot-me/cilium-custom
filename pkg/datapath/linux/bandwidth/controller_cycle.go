// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

// cycleInput 是控制器在一个周期内对单个受管 endpoint 的观测输入。
type cycleInput struct {
	epID       uint16
	request    uint64
	limit      uint64
	sentBytes  uint64 // 当前累计发送字节（来自 edt_info.sent_bytes）
	backlogNS  uint64 // 当前 EDT 积压（t_last - now）
	currentEff uint64 // 上一周期写回的 eff_bps
}

// rateController 持有跨周期的状态：每个 endpoint 上一周期的累计发送字节，
// 用于差值计算实际速率。lastLentIdle 记录上一周期借出的闲置 request 带宽，
// 供冗滞判断（如果 lender 本周期仍然闲置可以维持借出，避免反复借还震荡）。
type rateController struct {
	prevBytes    map[uint16]uint64
	lastLentIdle map[uint16]uint64
}

func newRateController() *rateController {
	return &rateController{
		prevBytes:    make(map[uint16]uint64),
		lastLentIdle: make(map[uint16]uint64),
	}
}

// runCycle 执行一个控制周期的纯计算部分：
//  1. 对每个 endpoint 用 sent_bytes 差值计算实际速率（计数回退视为不可用，
//     记 0 速率，不产生负值）。
//  2. 调用 AllocateEffBps 算出每个 endpoint 的新 eff_bps。
//  3. 更新 prevBytes 供下周期求差。
//
// 返回 epID -> eff_bps 映射，供调用方写回 Table[Edt]。map I/O 与写回不在此处，
// 以便纯函数式地测试算法与采样逻辑。
func (c *rateController) runCycle(inputs []cycleInput, p AllocParams, periodMS int) map[uint16]uint64 {
	pods := make([]PodState, len(inputs))
	for i, in := range inputs {
		prev, hasPrev := c.prevBytes[in.epID]
		var observed uint64
		// rateUnavailable：有上周期记录但本周期采样判定计数回退（cur<prev，
		// entry 重建/重置）。首次出现（无上周期记录）不算回退，按 0 速率正常处理。
		var rateUnavailable bool
		if hasPrev {
			if r, ok := sampleRate(prev, in.sentBytes, periodMS); ok {
				observed = r
			} else {
				rateUnavailable = true
			}
		}
		pods[i] = PodState{
			ID:              in.epID,
			Request:         in.request,
			Limit:           in.limit,
			Observed:        observed,
			BacklogNS:       in.backlogNS,
			CurrentEff:      in.currentEff,
			RateUnavailable: rateUnavailable,
		}
		// 更新跨周期状态。
		c.prevBytes[in.epID] = in.sentBytes
	}

	effs := AllocateEffBps(pods, p)

	out := make(map[uint16]uint64, len(inputs))
	for i, in := range inputs {
		out[in.epID] = effs[i]
	}

	// 清理已不存在的 endpoint 的跨周期状态，避免 prevBytes 和 lastLentIdle
	// 随 endpoint churn 无限增长。本周期 inputs 即当前存活集合。
	if len(c.prevBytes) > len(inputs) {
		live := make(map[uint16]struct{}, len(inputs))
		for _, in := range inputs {
			live[in.epID] = struct{}{}
		}
		for ep := range c.prevBytes {
			if _, ok := live[ep]; !ok {
				delete(c.prevBytes, ep)
			}
		}
		for ep := range c.lastLentIdle {
			if _, ok := live[ep]; !ok {
				delete(c.lastLentIdle, ep)
			}
		}
	}
	return out
}

// forget 在 endpoint 被删除时清理其跨周期状态，避免 prevBytes 和 lastLentIdle 泄漏。
func (c *rateController) forget(epID uint16) {
	delete(c.prevBytes, epID)
	delete(c.lastLentIdle, epID)
}
