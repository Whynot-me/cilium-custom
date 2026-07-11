// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import (
	"context"
	"log/slog"

	"github.com/cilium/hive/cell"
	"github.com/cilium/hive/job"
	"github.com/cilium/statedb"
	"github.com/cilium/statedb/reconciler"
	"golang.org/x/sys/unix"

	"github.com/cilium/cilium/pkg/bpf"
	"github.com/cilium/cilium/pkg/datapath/tables"
	"github.com/cilium/cilium/pkg/datapath/types"
	"github.com/cilium/cilium/pkg/logging/logfields"
	"github.com/cilium/cilium/pkg/maps/bwmap"
	"github.com/cilium/cilium/pkg/time"
)

// nowNS 返回 CLOCK_MONOTONIC 域的当前时间（纳秒）。必须与数据面
// edt_sched_departure 使用的 ktime_get_ns（同样是 monotonic-since-boot）同域，
// 这样控制器算出的 backlog = t_last - now 才有意义。
func nowNS() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return uint64(ts.Sec)*1_000_000_000 + uint64(ts.Nsec)
}

// controllerParams 是节点带宽控制器周期循环的依赖。
type controllerParams struct {
	cell.In

	Log      *slog.Logger
	Config   types.BandwidthConfig
	DB       *statedb.DB
	EdtTable statedb.RWTable[bwmap.Edt]
	Devices  statedb.Table[*tables.Device]
	Jobs     job.Group
	Metrics  controllerMetrics
}

// bandwidthController 在每个控制周期观测每 pod 实际速率、计算 eff_bps、
// 写回 Table[Edt]（由现有 reconciler 同步到 cilium_throttle map）。
type bandwidthController struct {
	p    controllerParams
	rc   *rateController
	read linkSpeedReader
	// probeOK 记录上一周期 C 探测是否成功，用于日志退避：连续失败不刷屏，
	// 仅在状态变化（首次失败/恢复成功）时记录。初始为 true，使第一次失败会报。
	probeOK bool
}

// probeLogDecision 根据上一周期与本周期的探测结果，决定是否记录日志。
// 连续失败静默（已有 metric 计数），仅状态变化时记录：首次失败 Warn、恢复 Info。
func probeLogDecision(prevOK, nowOK bool) (warn, recovered bool) {
	if !nowOK {
		return prevOK, false // 仅当上次成功（含初始）时才 Warn
	}
	return false, !prevOK // 上次失败、本次成功 -> 恢复
}

// registerController 注册周期控制器。仅在带宽管理与 request 特性都开启时生效。
func registerController(p controllerParams) error {
	if !p.Config.EnableBandwidthManager || !p.Config.EnableBandwidthRequest {
		return nil
	}
	if err := p.Config.Validate(); err != nil {
		return err
	}

	c := &bandwidthController{
		p:       p,
		rc:      newRateController(),
		read:    sysfsLinkSpeedMbps,
		probeOK: true, // 初始视为成功，使首次探测失败会记录一次
	}

	period := time.Duration(p.Config.BandwidthControlPeriodMS) * time.Millisecond
	p.Jobs.Add(job.Timer("bandwidth-request-controller", c.reconcileCycle, period))
	return nil
}

// reconcileCycle 是一个控制周期的实时部分：探测 C、从 BPF map 读观测、读 Edt
// 表的 request/limit、跑算法、把 eff_bps 写回 Edt 表。
func (c *bandwidthController) reconcileCycle(ctx context.Context) error {
	// 1. 探测节点可分配带宽 C。失败则本周期跳过（保持纯 limit 行为）。
	var capacity uint64
	if v := c.p.Config.NodeCapacityBytes; v > 0 {
		// 手工覆盖：跳过设备探测，直接使用配置值。
		capacity = v
		c.p.Metrics.NodeCapacity.Set(float64(capacity))
	} else {
		devs := c.selectedDeviceNames()
		var err error
		capacity, err = computeNodeCapacity(devs, c.p.Config.NodeBandwidthFraction, c.read)
		if err != nil {
			c.p.Metrics.ProbeFailures.Inc()
			// 日志退避：连续失败不刷屏，仅首次失败记录一次（metric 持续计数）。
			if warn, _ := probeLogDecision(c.probeOK, false); warn {
				c.p.Log.Warn("无法探测节点链路速率，本周期跳过动态带宽分配，保持纯 limit 行为",
					logfields.Error, err)
			}
			c.probeOK = false
			return nil
		}
		if _, recovered := probeLogDecision(c.probeOK, true); recovered {
			c.p.Log.Info("节点链路速率探测已恢复，继续动态带宽分配")
		}
		c.probeOK = true
		c.p.Metrics.NodeCapacity.Set(float64(capacity))
	}

	// 2. 从 cilium_throttle map 读取每个 entry 的观测值（sent_bytes/t_last/
	//    eff_bps）。键是 EdtId(endpoint aggregate id)。
	type obs struct {
		sentBytes uint64
		tLast     uint64
		effBps    uint64
	}
	now := nowNS()
	observed := make(map[uint16]obs)
	tm := bwmap.ThrottleMap()
	if err := tm.DumpWithCallback(func(k bpf.MapKey, v bpf.MapValue) {
		id := k.(*bwmap.EdtId)
		info := v.(*bwmap.EdtInfo)
		var backlog uint64
		if info.TimeLast > now {
			backlog = info.TimeLast - now
		}
		observed[uint16(id.Id)] = obs{
			sentBytes: info.SentBytes,
			tLast:     backlog,
			effBps:    info.EffBps,
		}
	}); err != nil {
		// dump 失败时 observed 为空，全部 pod 本周期退化为无观测；记录告警。
		c.p.Metrics.CycleErrors.Inc()
		c.p.Log.Warn("读取 cilium_throttle map 失败，本周期观测缺失", logfields.Error, err)
	}

	// 3. 读 Edt 表拿到 request/limit，组装 cycle 输入。
	txn := c.p.DB.ReadTxn()
	var inputs []cycleInput
	for e := range c.p.EdtTable.All(txn) {
		o := observed[e.EndpointID]
		inputs = append(inputs, cycleInput{
			epID:       e.EndpointID,
			request:    e.Request,
			limit:      effectiveLimit(e.BytesPerSecond, capacity),
			sentBytes:  o.sentBytes,
			backlogNS:  o.tLast,
			currentEff: o.effBps,
		})
	}
	if len(inputs) == 0 {
		c.p.Metrics.ManagedPods.Set(0)
		return nil
	}
	c.p.Metrics.ManagedPods.Set(float64(len(inputs)))

	// 4. 跑算法。收敛参数全部来自可配置项，便于现场调优。
	params := AllocParams{
		Capacity:            capacity,
		BestEffortPct:       uint64(c.p.Config.BestEffortFloorPct),
		Alpha:               uint64(c.p.Config.ConvergeAlphaPct),
		AlphaUp:             uint64(c.p.Config.ConvergeAlphaUpPct),
		ReclaimCycles:       uint64(c.p.Config.ReclaimCycles),
		SaturatedPct:        uint64(c.p.Config.SaturatedPct),
		BacklogThreshN:      uint64(c.p.Config.BacklogThresholdNS),
		IdleHysteresisBytes: capacity * uint64(c.p.Config.IdleHysteresisPct) / 100,
		LentIdle:            c.rc.lastLentIdle,
	}
	effs := c.rc.runCycle(inputs, params, c.p.Config.BandwidthControlPeriodMS)

	// 5. 把新的 eff_bps 写回 Edt 表（reconciler 负责同步到 map）。
	wtxn := c.p.DB.WriteTxn(c.p.EdtTable)
	defer wtxn.Commit()
	for epID, eff := range effs {
		obj, _, found := c.p.EdtTable.Get(wtxn, bwmap.EdtIDIndex.Query(epID))
		if !found {
			continue
		}
		if obj.EffBps == eff {
			continue // 无变化，避免无谓的 reconcile。
		}
		obj.EffBps = eff
		obj.Status = reconciler.StatusPending()
		if _, _, err := c.p.EdtTable.Insert(wtxn, obj); err != nil {
			c.p.Log.Warn("写回 eff_bps 失败", logfields.Error, err, logfields.EndpointID, epID)
			continue
		}
		c.p.Metrics.EffBpsWrites.Inc()
	}
	return nil
}

// selectedDeviceNames 返回被选作 egress 出口的物理设备名列表。
// 跳过虚拟设备（tun、veth、bridge 等），仅累加物理网卡以确保计算
// 节点容量时以真实链路速率为依据。
func (c *bandwidthController) selectedDeviceNames() []string {
	txn := c.p.DB.ReadTxn()
	var names []string
	for d := range c.p.Devices.All(txn) {
		if d.Selected && !isVirtualDevice(d.Type) {
			names = append(names, d.Name)
		}
	}
	return names
}

// effectiveLimit 返回 pod 参与分配时的有效 limit。未配 limit（bps==0，egress
// 注解为空）时 spec 规定 limit 视为节点可分配带宽 capacity(C)，否则配了 request
// 不配 limit 的 pod 会被算法 clamp 到 limit=0、request 失效。已配 limit 时原样返回。
func effectiveLimit(bps, capacity uint64) uint64 {
	if bps == 0 {
		return capacity
	}
	return bps
}
