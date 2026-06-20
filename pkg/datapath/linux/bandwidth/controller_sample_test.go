// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import "testing"

// 正常情况：速率 = (当前累计 - 上次累计) / 周期秒数。
func TestSampleRate_Normal(t *testing.T) {
	// 1s 内发了 1_000_000 字节 -> 1_000_000 B/s。
	r, ok := sampleRate(1_000_000, 2_000_000, 1000) // prev, cur, periodMS
	if !ok {
		t.Fatalf("正常采样应有效")
	}
	if r != 1_000_000 {
		t.Fatalf("速率 = %d, want 1_000_000", r)
	}
}

// 半秒周期：速率按周期归一化。
func TestSampleRate_SubSecondPeriod(t *testing.T) {
	r, ok := sampleRate(0, 100_000, 200) // 200ms 内 100_000 字节
	if !ok {
		t.Fatalf("应有效")
	}
	// 100_000 / 0.2s = 500_000 B/s
	if r != 500_000 {
		t.Fatalf("速率 = %d, want 500_000", r)
	}
}

// 计数器回退（重置/entry 重建）：cur < prev，本周期速率不可用，绝不产负值。
func TestSampleRate_CounterReset(t *testing.T) {
	_, ok := sampleRate(5_000_000, 1_000, 1000)
	if ok {
		t.Fatalf("计数回退时应标记不可用")
	}
}

// 首次采样无上一周期值：交给调用方处理，这里 prev==cur 视为 0 速率有效。
func TestSampleRate_NoTraffic(t *testing.T) {
	r, ok := sampleRate(1000, 1000, 1000)
	if !ok || r != 0 {
		t.Fatalf("无流量应为有效的 0 速率, got r=%d ok=%v", r, ok)
	}
}
