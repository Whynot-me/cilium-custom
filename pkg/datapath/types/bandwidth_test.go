// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package types

import "testing"

// TestBandwidthConfigRequestDefaults 验证 request 特性相关配置的默认值：
// 默认关闭（EnableBandwidthRequest=false），其余参数取设计文档约定的默认。
func TestBandwidthConfigRequestDefaults(t *testing.T) {
	c := DefaultBandwidthConfig
	if c.EnableBandwidthRequest {
		t.Errorf("EnableBandwidthRequest 默认应为 false")
	}
	if c.NodeBandwidthFraction <= 0 || c.NodeBandwidthFraction > 1 {
		t.Errorf("NodeBandwidthFraction 默认应在 (0,1]，got %v", c.NodeBandwidthFraction)
	}
	// 收敛参数默认值应落在各自合法区间内。
	if c.ConvergeAlphaPct <= 0 || c.ConvergeAlphaPct > 100 {
		t.Errorf("ConvergeAlphaPct 默认应在 (0,100]，got %d", c.ConvergeAlphaPct)
	}
	if c.ConvergeAlphaUpPct <= 0 || c.ConvergeAlphaUpPct > 100 {
		t.Errorf("ConvergeAlphaUpPct 默认应在 (0,100]，got %d", c.ConvergeAlphaUpPct)
	}
	if c.ReclaimCycles == 0 {
		t.Errorf("ReclaimCycles 默认应 >= 1")
	}
	if c.SaturatedPct == 0 || c.SaturatedPct > 100 {
		t.Errorf("SaturatedPct 默认应在 (0,100]，got %d", c.SaturatedPct)
	}
	if c.BacklogThresholdNS != 1000000 {
		t.Errorf("BacklogThresholdNS 默认应为 1000000 (1ms)，got %d", c.BacklogThresholdNS)
	}
	if c.IdleHysteresisPct != 4 {
		t.Errorf("IdleHysteresisPct 默认应为 4，got %d", c.IdleHysteresisPct)
	}
}

// TestBandwidthConfigValidate 验证参数边界校验。
func TestBandwidthConfigValidate(t *testing.T) {
	cases := []struct {
		name    string
		mut     func(*BandwidthConfig)
		wantErr bool
	}{
		{"默认有效", func(c *BandwidthConfig) {}, false},
		{"系数为0无效", func(c *BandwidthConfig) { c.NodeBandwidthFraction = 0 }, true},
		{"系数>1无效", func(c *BandwidthConfig) { c.NodeBandwidthFraction = 1.5 }, true},
		{"系数=1有效", func(c *BandwidthConfig) { c.NodeBandwidthFraction = 1.0 }, false},
		{"周期过小无效", func(c *BandwidthConfig) { c.BandwidthControlPeriodMS = 10 }, true},
		{"周期过大无效", func(c *BandwidthConfig) { c.BandwidthControlPeriodMS = 5000 }, true},
		{"周期100ms有效", func(c *BandwidthConfig) { c.BandwidthControlPeriodMS = 100 }, false},
		{"周期1000ms有效", func(c *BandwidthConfig) { c.BandwidthControlPeriodMS = 1000 }, false},
		{"地板百分比>100无效", func(c *BandwidthConfig) { c.BestEffortFloorPct = 150 }, true},
		{"alpha 为0无效", func(c *BandwidthConfig) { c.ConvergeAlphaPct = 0 }, true},
		{"alpha>100无效", func(c *BandwidthConfig) { c.ConvergeAlphaPct = 101 }, true},
		{"alphaUp 为0无效", func(c *BandwidthConfig) { c.ConvergeAlphaUpPct = 0 }, true},
		{"alphaUp>100无效", func(c *BandwidthConfig) { c.ConvergeAlphaUpPct = 101 }, true},
		{"reclaimCycles 为0无效", func(c *BandwidthConfig) { c.ReclaimCycles = 0 }, true},
		{"saturatedPct 为0无效", func(c *BandwidthConfig) { c.SaturatedPct = 0 }, true},
		{"saturatedPct>100无效", func(c *BandwidthConfig) { c.SaturatedPct = 101 }, true},
		{"backlog 阈值为负无效", func(c *BandwidthConfig) { c.BacklogThresholdNS = -1 }, true},
		{"backlog 阈值为0有效", func(c *BandwidthConfig) { c.BacklogThresholdNS = 0 }, false},
		{"hysteresis -1 invalid", func(c *BandwidthConfig) { c.IdleHysteresisPct = -1 }, true},
		{"hysteresis 51 invalid", func(c *BandwidthConfig) { c.IdleHysteresisPct = 51 }, true},
		{"hysteresis 0 valid off", func(c *BandwidthConfig) { c.IdleHysteresisPct = 0 }, false},
		{"hysteresis 50 valid max", func(c *BandwidthConfig) { c.IdleHysteresisPct = 50 }, false},
		{"hysteresis 4 valid default", func(c *BandwidthConfig) { c.IdleHysteresisPct = 4 }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultBandwidthConfig
			c.EnableBandwidthRequest = true
			tc.mut(&c)
			err := c.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("期望校验失败，但通过了")
			}
			if !tc.wantErr && err != nil {
				t.Errorf("期望校验通过，但失败：%v", err)
			}
		})
	}
}

// TestBandwidthConfigIdleHysteresisPctFlag 验证闲置迟滞百分比 flag 常量与结构体字段存在。
func TestBandwidthConfigIdleHysteresisPctFlag(t *testing.T) {
	if IdleHysteresisPctFlag != "bandwidth-idle-hysteresis-percent" {
		t.Errorf("IdleHysteresisPctFlag 常量未正确定义")
	}
	c := DefaultBandwidthConfig
	_ = c.IdleHysteresisPct // 编译期验证字段存在
}
