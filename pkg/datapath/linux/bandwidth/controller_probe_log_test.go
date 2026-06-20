// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import "testing"

// S3 回归：探测状态机决定何时记录日志，避免连续失败刷屏。
// prevOK=上一周期是否成功，nowOK=本周期是否成功。
func TestProbeLogDecision(t *testing.T) {
	cases := []struct {
		name        string
		prevOK      bool
		nowOK       bool
		wantWarn    bool // 失败且应告警
		wantRecover bool // 恢复且应记录
	}{
		{"首次失败应告警", true, false, true, false},   // 初始 probeOK=true，第一次失败要报
		{"连续失败不刷屏", false, false, false, false}, // 上次已失败，本次静默
		{"失败后恢复记录", false, true, false, true},   // 恢复打一条 Info
		{"持续成功不记录", true, true, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			warn, recover := probeLogDecision(tc.prevOK, tc.nowOK)
			if warn != tc.wantWarn {
				t.Errorf("warn=%v, want %v", warn, tc.wantWarn)
			}
			if recover != tc.wantRecover {
				t.Errorf("recover=%v, want %v", recover, tc.wantRecover)
			}
		})
	}
}
