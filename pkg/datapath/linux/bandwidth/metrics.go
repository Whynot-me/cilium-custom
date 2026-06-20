// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import (
	"github.com/cilium/cilium/pkg/metrics"
	"github.com/cilium/cilium/pkg/metrics/metric"
)

// controllerMetrics 暴露节点带宽控制器的可观测指标，用于生产排障：
// 为什么某 pod 没拿到 request、C 探测是否正常、控制器是否在工作。
type controllerMetrics struct {
	// NodeCapacity 是当前探测到的节点可分配带宽 C（bytes/sec）。
	NodeCapacity metric.Gauge
	// ManagedPods 是本周期受控制器管理的 pod 数。
	ManagedPods metric.Gauge
	// ProbeFailures 是链路速率探测失败的累计次数（退回纯 limit）。
	ProbeFailures metric.Counter
	// EffBpsWrites 是写回 eff_bps 的累计次数（reconcile 触发量）。
	EffBpsWrites metric.Counter
	// CycleErrors 是控制周期出错（如 map dump 失败）的累计次数。
	CycleErrors metric.Counter
}

func newControllerMetrics() controllerMetrics {
	const subsystem = "bandwidth_request"
	return controllerMetrics{
		NodeCapacity: metric.NewGauge(metric.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "node_capacity_bytes",
			Help:      "Detected assignable node egress bandwidth C in bytes/sec",
		}),
		ManagedPods: metric.NewGauge(metric.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "managed_pods",
			Help:      "Number of pods managed by the bandwidth request controller this cycle",
		}),
		ProbeFailures: metric.NewCounter(metric.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "probe_failures_total",
			Help:      "Total link-speed probe failures that fell back to plain limit behaviour",
		}),
		EffBpsWrites: metric.NewCounter(metric.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "eff_bps_writes_total",
			Help:      "Total eff_bps write-backs to the throttle table",
		}),
		CycleErrors: metric.NewCounter(metric.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: subsystem,
			Name:      "cycle_errors_total",
			Help:      "Total control-cycle errors (e.g. throttle map dump failures)",
		}),
	}
}
