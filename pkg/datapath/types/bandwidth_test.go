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
