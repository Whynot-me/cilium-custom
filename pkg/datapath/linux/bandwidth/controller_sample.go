// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

// sampleRate 计算一个 endpoint 在本控制周期内的实际发送速率（bytes/sec），
// 输入为上一周期与当前周期的累计发送字节（sent_bytes）以及周期时长（毫秒）。
//
// 当 cur < prev（计数器被重置或 entry 被重建）时，返回 ok=false 表示本周期
// 速率不可用——调用方应据此跳过该 pod 的速率相关决策，绝不产生负速率或异常
// 分配。无流量（cur == prev）返回有效的 0 速率。
func sampleRate(prev, cur uint64, periodMS int) (uint64, bool) {
	if cur < prev {
		// 计数回退：重置 / entry 重建。本周期不可用。
		return 0, false
	}
	if periodMS <= 0 {
		return 0, false
	}
	delta := cur - prev
	// delta 字节 / (periodMS/1000) 秒 = delta * 1000 / periodMS 字节/秒。
	return delta * 1000 / uint64(periodMS), true
}
