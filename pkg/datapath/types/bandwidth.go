// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package types

import (
	"fmt"

	"github.com/spf13/pflag"
)

const (
	EnableBandwidthManagerFlag = "enable-bandwidth-manager"
	EnableBBRFlag              = "enable-bbr"

	// EnableBandwidthRequestFlag 开启 egress 带宽 request 保证与动态借用。
	EnableBandwidthRequestFlag = "enable-bandwidth-request"
	// NodeBandwidthFractionFlag 是节点链路速率的缩放系数 k∈(0,1]，
	// 可分配带宽 C = 探测链路速率 × k，(1-k) 留给 host 自身流量。
	NodeBandwidthFractionFlag = "node-bandwidth-fraction"
	// BandwidthControlPeriodMSFlag 是控制器周期（毫秒），范围 100–1000。
	BandwidthControlPeriodMSFlag = "bandwidth-control-period-ms"
	// BestEffortFloorPctFlag 是预留给 best-effort pod 的节点带宽百分比。
	BestEffortFloorPctFlag = "bandwidth-best-effort-floor-percent"
)

type BandwidthConfig struct {
	// EnableBandwidthManager enables EDT-based pacing
	EnableBandwidthManager bool

	// EnableBBR enables BBR TCP congestion control for the node including Pods
	EnableBBR bool

	// EnableBandwidthRequest 开启 egress 带宽 request 保证与动态借用算法。
	// 关闭时行为与原有纯 limit 完全一致。
	EnableBandwidthRequest bool

	// NodeBandwidthFraction 是节点链路速率缩放系数 k∈(0,1]。
	NodeBandwidthFraction float64

	// BandwidthControlPeriodMS 是节点带宽控制器的运行周期（毫秒，100–1000）。
	BandwidthControlPeriodMS int

	// BestEffortFloorPct 是预留给 best-effort pod 的节点带宽百分比（0–100）。
	BestEffortFloorPct int
}

func (def BandwidthConfig) Flags(flags *pflag.FlagSet) {
	flags.Bool(EnableBandwidthManagerFlag, def.EnableBandwidthManager, "Enable BPF bandwidth manager")
	flags.Bool(EnableBBRFlag, def.EnableBBR, "Enable BBR for the bandwidth manager")
	flags.Bool(EnableBandwidthRequestFlag, def.EnableBandwidthRequest, "Enable egress bandwidth request guarantee with dynamic borrowing")
	flags.Float64(NodeBandwidthFractionFlag, def.NodeBandwidthFraction, "Fraction (0,1] of the detected NIC link speed usable as the node's assignable egress bandwidth")
	flags.Int(BandwidthControlPeriodMSFlag, def.BandwidthControlPeriodMS, "Node bandwidth controller period in milliseconds (100-1000)")
	flags.Int(BestEffortFloorPctFlag, def.BestEffortFloorPct, "Percent of node bandwidth reserved as a floor for best-effort pods")
}

// Validate 校验 request 特性相关配置项的取值范围。仅在 EnableBandwidthRequest
// 为 true 时执行严格校验。
func (c BandwidthConfig) Validate() error {
	if !c.EnableBandwidthRequest {
		return nil
	}
	if c.NodeBandwidthFraction <= 0 || c.NodeBandwidthFraction > 1 {
		return fmt.Errorf("--%s must be in (0,1], got %v", NodeBandwidthFractionFlag, c.NodeBandwidthFraction)
	}
	if c.BandwidthControlPeriodMS < 100 || c.BandwidthControlPeriodMS > 1000 {
		return fmt.Errorf("--%s must be in [100,1000] ms, got %d", BandwidthControlPeriodMSFlag, c.BandwidthControlPeriodMS)
	}
	if c.BestEffortFloorPct < 0 || c.BestEffortFloorPct > 100 {
		return fmt.Errorf("--%s must be in [0,100], got %d", BestEffortFloorPctFlag, c.BestEffortFloorPct)
	}
	return nil
}

var DefaultBandwidthConfig = BandwidthConfig{
	EnableBandwidthManager: false,
	EnableBBR:              false,

	EnableBandwidthRequest:   false,
	NodeBandwidthFraction:    0.9,
	BandwidthControlPeriodMS: 200,
	BestEffortFloorPct:       5,
}

type BandwidthManager interface {
	BBREnabled() bool
	Enabled() bool

	UpdateBandwidthLimit(endpointID uint16, bytesPerSecond uint64, prio uint32)
	DeleteBandwidthLimit(endpointID uint16)
}
