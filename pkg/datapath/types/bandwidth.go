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
	// ConvergeAlphaPctFlag 慢步长 EMA 系数（百分比）。
	ConvergeAlphaPctFlag = "bandwidth-converge-alpha-percent"
	// ConvergeAlphaUpPctFlag 快升步长 EMA 系数（百分比）。
	ConvergeAlphaUpPctFlag = "bandwidth-converge-alpha-up-percent"
	// ReclaimCyclesFlag 保 request 收回的周期上界。
	ReclaimCyclesFlag = "bandwidth-reclaim-cycles"
	// SaturatedPctFlag 饱和率阈值 β（百分比）。
	SaturatedPctFlag = "bandwidth-saturated-percent"
	// BacklogThresholdNSFlag 是 EDT 积压需求判定主信号阈值（纳秒）：
	// t_last-now 超过该值视为 pod 想要更多带宽。
	BacklogThresholdNSFlag = "bandwidth-backlog-threshold-ns"
	// IdleHysteresisPctFlag 是每个出借者闲置迟滞带宽百分比。
	// 控制借出闲置 request 时保留多少空闲容量给出借者（0=关闭，0-50）。
	IdleHysteresisPctFlag = "bandwidth-idle-hysteresis-percent"

	// NodeCapacityBytesFlag 是手工覆盖节点可分配 egress 带宽 C 的配置项
	// （bytes/sec）。0 表示自动探测设备链路速率，>0 时跳过探测直接使用该值。
	NodeCapacityBytesFlag = "bandwidth-node-capacity-bytes"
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
	BestEffortFloorPct int `mapstructure:"bandwidth-best-effort-floor-percent"`

	// ConvergeAlphaPct 是慢步长 EMA 系数（百分比，1–100），用于争用/再平衡时
	// 平滑调整 eff_bps。
	ConvergeAlphaPct int `mapstructure:"bandwidth-converge-alpha-percent"`

	// ConvergeAlphaUpPct 是快升步长 EMA 系数（百分比，1–100），用于节点有真实
	// 空余（冷启动）时快速拉升 eff_bps。
	ConvergeAlphaUpPct int `mapstructure:"bandwidth-converge-alpha-up-percent"`

	// ReclaimCycles 是保 request 收回的周期上界（>=1）。
	ReclaimCycles int `mapstructure:"bandwidth-reclaim-cycles"`

	// SaturatedPct 是饱和率阈值 β（百分比，1–100）：observed >= β%·eff 视为
	// 饱和（需求判定的辅助信号）。
	SaturatedPct int `mapstructure:"bandwidth-saturated-percent"`

	// BacklogThresholdNS 是需求判定主信号阈值（纳秒，>=0）：采样时某 pod 的
	// t_last-now 超过该值视为想要更多带宽。默认 200ms，过滤 TCP cwnd 突发
	// （典型 64 包 × 1500B ÷ 5Mbps ≈ 150ms），同时仍小于 FQ horizon（2s）
	// 保留对真拥塞的响应。
	BacklogThresholdNS int `mapstructure:"bandwidth-backlog-threshold-ns"`

	// IdleHysteresisPct 是每个出借者闲置迟滞带宽百分比（0=关闭，0-50）。
	// 控制从 request pod 借出闲置 request 时保留多少空闲带宽给出借者，
	// 降低出借者从闲置恢复时被反压的概率。
	IdleHysteresisPct int `mapstructure:"bandwidth-idle-hysteresis-percent"`

	// NodeCapacityBytes 是手工覆盖的节点可分配 egress 带宽（bytes/sec）。
	// 0 表示自动探测；>0 时跳过探测直接使用此值。
	NodeCapacityBytes uint64 `mapstructure:"bandwidth-node-capacity-bytes"`
}

func (def BandwidthConfig) Flags(flags *pflag.FlagSet) {
	flags.Bool(EnableBandwidthManagerFlag, def.EnableBandwidthManager, "Enable BPF bandwidth manager")
	flags.Bool(EnableBBRFlag, def.EnableBBR, "Enable BBR for the bandwidth manager")
	flags.Bool(EnableBandwidthRequestFlag, def.EnableBandwidthRequest, "Enable egress bandwidth request guarantee with dynamic borrowing")
	flags.Float64(NodeBandwidthFractionFlag, def.NodeBandwidthFraction, "Fraction (0,1] of the detected NIC link speed usable as the node's assignable egress bandwidth")
	flags.Int(BandwidthControlPeriodMSFlag, def.BandwidthControlPeriodMS, "Node bandwidth controller period in milliseconds (100-1000)")
	flags.Int(BestEffortFloorPctFlag, def.BestEffortFloorPct, "Percent of node bandwidth reserved as a floor for best-effort pods")
	flags.Int(ConvergeAlphaPctFlag, def.ConvergeAlphaPct, "EMA slow-step percent (1-100) used when adjusting eff_bps under contention")
	flags.Int(ConvergeAlphaUpPctFlag, def.ConvergeAlphaUpPct, "EMA fast-ramp percent (1-100) used when the node has spare capacity")
	flags.Int(ReclaimCyclesFlag, def.ReclaimCycles, "Upper bound in cycles for reclaiming bandwidth to protect a request")
	flags.Int(SaturatedPctFlag, def.SaturatedPct, "Saturation threshold percent (1-100): observed >= pct*eff_bps counts as wanting more")
	flags.Int(BacklogThresholdNSFlag, def.BacklogThresholdNS, "EDT backlog threshold in ns above which a pod is deemed to want more bandwidth")
	flags.Int(IdleHysteresisPctFlag, def.IdleHysteresisPct, "Percent of node bandwidth for per-lender idle hysteresis (0=off, 0-50)")
	flags.Uint64(NodeCapacityBytesFlag, def.NodeCapacityBytes, "Manual override of node egress bandwidth capacity C in bytes/sec (0=auto-detect)")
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
	if c.ConvergeAlphaPct < 1 || c.ConvergeAlphaPct > 100 {
		return fmt.Errorf("--%s must be in [1,100], got %d", ConvergeAlphaPctFlag, c.ConvergeAlphaPct)
	}
	if c.ConvergeAlphaUpPct < 1 || c.ConvergeAlphaUpPct > 100 {
		return fmt.Errorf("--%s must be in [1,100], got %d", ConvergeAlphaUpPctFlag, c.ConvergeAlphaUpPct)
	}
	if c.ReclaimCycles < 1 {
		return fmt.Errorf("--%s must be >= 1, got %d", ReclaimCyclesFlag, c.ReclaimCycles)
	}
	if c.SaturatedPct < 1 || c.SaturatedPct > 100 {
		return fmt.Errorf("--%s must be in [1,100], got %d", SaturatedPctFlag, c.SaturatedPct)
	}
	if c.BacklogThresholdNS < 0 {
		return fmt.Errorf("--%s must be >= 0, got %d", BacklogThresholdNSFlag, c.BacklogThresholdNS)
	}
	if c.IdleHysteresisPct < 0 || c.IdleHysteresisPct > 50 {
		return fmt.Errorf("--%s must be in [0,50], got %d", IdleHysteresisPctFlag, c.IdleHysteresisPct)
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
	ConvergeAlphaPct:         50,
	ConvergeAlphaUpPct:       100,
	ReclaimCycles:            2,
	SaturatedPct:             90,
	BacklogThresholdNS:       1000000, // 1ms：过滤单包级抖动，又远小于控制周期
	IdleHysteresisPct:        4,
	NodeCapacityBytes:        0, // 0 = 自动探测
}

type BandwidthManager interface {
	BBREnabled() bool
	Enabled() bool

	UpdateBandwidthLimit(endpointID uint16, bytesPerSecond uint64, request uint64, prio uint32)
	DeleteBandwidthLimit(endpointID uint16)
}
