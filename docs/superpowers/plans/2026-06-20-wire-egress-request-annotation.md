---
change: wire-egress-request-annotation
design-doc: docs/superpowers/specs/2026-06-20-wire-egress-request-annotation-design.md
base-ref: d4e42803ab1c41b4f86c60a21692efca350fc971
---

# 打通 egress request 注解通路 + backlog 阈值可配 — 实现计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** 让 egress request 注解 `bandwidth.cilium.io/egress-request` 端到端落入 `Table[Edt].Request`，并把控制器 backlog 阈值做成可配 flag。

**Architecture:** 沿现有 limit 传递链逐层透传 request 参数（`UpdateBandwidthPolicy`→`UpdateBandwidthLimit`→`NewEdt`→`Edt.Request`，`edtInfoFromEdt` 已映射到 map）；request 复用 `GetBytesPerSec` 解析；request>limit 不在注解层 clamp（依赖控制器层兜底）；控制器把 `limit==0` 视为 C；新增 `BacklogThresholdNS` flag 替换硬编码 0。

**Tech Stack:** Go, Cilium hive/cell, statedb, pflag。

## Global Constraints

- 输出与注释用中文（与前一 change 保持一致）。
- 不改 BPF 数据面、`EdtInfo` 布局、alignchecker、reconciler ops、capacity 探测。
- 未配 request 注解的 pod 行为必须与现有 best-effort 完全一致（兼容回退）。
- 每个 task 验收后 tasks.md 打勾 + 独立 commit。
- request 值单位与 limit 一致（bytes/sec，经 `GetBytesPerSec`）。

## 源码锚点（已核实，base-ref d4e42803ab）

- 注解常量 `pkg/datapath/linux/bandwidth/bandwidth.go:33` `EgressBandwidthRequest`（已存在）。
- 接口 `pkg/datapath/types/bandwidth.go:132` `UpdateBandwidthLimit(endpointID uint16, bytesPerSecond uint64, prio uint32)`。
- 实现 `pkg/datapath/linux/bandwidth/bandwidth.go:88`；`NewEdt` 调用在 L102（host）、L107（pod）。
- fake `pkg/datapath/fake/types/bandwidth.go:15`。
- 唯一真实调用方 `pkg/endpoint/events.go:267`；`EndpointPolicyBandwidthEvent` 字段定义需查 events.go。
- `pkg/maps/bwmap/table.go:73` `NewEdt`；`edtInfoFromEdt` L103（已映射 Request，不改）。
- `UpdateBandwidthPolicy` 定义 `pkg/endpoint/policy.go:1092`；调用 `pkg/endpoint/endpoint.go:1790`、`pkg/k8s/watchers/pod.go:506`。
- `pkg/k8s/watchers/pod.go:432` `annoChangedBandwidth`（只看 EgressBandwidth）。
- 控制器 `pkg/datapath/linux/bandwidth/controller.go:163-171` `AllocParams` 组装（`BacklogThreshN: 0`）；`cycleInput` 组装 L145-155。
- 配置 `pkg/datapath/types/bandwidth.go`：`BandwidthConfig` 结构、`Flags`、`Validate`、`DefaultBandwidthConfig`。

---

## Task 1: bwmap.NewEdt 新增 request 参数

**Files:**
- Modify: `pkg/maps/bwmap/table.go:73-81`（`NewEdt`）
- Modify: `pkg/datapath/linux/bandwidth/bandwidth.go:100-108`（两处 `NewEdt` 调用）
- Test: `pkg/maps/bwmap/bwmap_test.go`

**Interfaces:**
- Produces: `func NewEdt(endpointID uint16, bytesPerSecond uint64, request uint64, prio uint32) Edt`，设置 `Request: request`。

- [x] **Step 1: 写失败测试** — 在 `bwmap_test.go` 新增：

```go
func TestNewEdtSetsRequest(t *testing.T) {
	e := NewEdt(7, 1000, 250, 2)
	require.Equal(t, uint64(250), e.Request)
	require.Equal(t, uint64(1000), e.BytesPerSecond)
	// Request 必须随 BinaryValue 落入 EdtInfo
	v := edtInfoFromEdt(e)
	require.Equal(t, uint64(250), v.Request)
}
```

- [x] **Step 2: 运行确认失败** — `go test ./pkg/maps/bwmap/ -run TestNewEdtSetsRequest`，预期编译失败（NewEdt 参数数量不符）。

- [x] **Step 3: 改 NewEdt 签名**

```go
func NewEdt(endpointID uint16, bytesPerSecond uint64, request uint64, prio uint32) Edt {
	return Edt{
		EndpointID:      endpointID,
		BytesPerSecond:  bytesPerSecond,
		Request:         request,
		Prio:            prio,
		TimeHorizonDrop: uint64(DefaultDropHorizon),
		Status:          reconciler.StatusPending(),
	}
}
```

- [x] **Step 4: 改 bandwidth.go 两处调用** — host endpoint 无 request（传 0），pod 暂传 0（Task 3 接通真实值）：

```go
// L102 host endpoint
bwmap.NewEdt(hostEpID, 0, 0, GuaranteedQoSDefaultPriority),
// L107 pod
bwmap.NewEdt(epID, bytesPerSecond, 0, prio),
```

- [x] **Step 5: 运行测试通过** — `go test ./pkg/maps/bwmap/ -run TestNewEdtSetsRequest`，预期 PASS。

- [x] **Step 6: commit**

```bash
git add pkg/maps/bwmap/table.go pkg/maps/bwmap/bwmap_test.go pkg/datapath/linux/bandwidth/bandwidth.go
git commit -m "bwmap: NewEdt 新增 request 参数并写入 Edt.Request"
```

---

## Task 2: UpdateBandwidthLimit 接口与实现新增 request 参数

**Files:**
- Modify: `pkg/datapath/types/bandwidth.go:132`（接口）
- Modify: `pkg/datapath/linux/bandwidth/bandwidth.go:88`（manager 实现 + L107 调用）
- Modify: `pkg/datapath/fake/types/bandwidth.go:15`（fake 实现）

**Interfaces:**
- Produces: `UpdateBandwidthLimit(endpointID uint16, bytesPerSecond uint64, request uint64, prio uint32)`（接口、manager、fake 三处一致）。

- [x] **Step 1: 改接口签名** — `pkg/datapath/types/bandwidth.go:132`：

```go
	UpdateBandwidthLimit(endpointID uint16, bytesPerSecond uint64, request uint64, prio uint32)
```

- [x] **Step 2: 改 manager 实现** — `pkg/datapath/linux/bandwidth/bandwidth.go:88` 签名 + L107 `NewEdt` 调用传 request：

```go
func (m *manager) UpdateBandwidthLimit(epID uint16, bytesPerSecond uint64, request uint64, prio uint32) {
	...
		m.params.EdtTable.Insert(
			txn,
			bwmap.NewEdt(epID, bytesPerSecond, request, prio),
		)
	...
}
```

- [x] **Step 3: 改 fake 实现** — `pkg/datapath/fake/types/bandwidth.go:15`，签名同步（实现体保持空/记录即可，按现有风格）。

- [x] **Step 4: 编译验证** — `go build ./pkg/datapath/... ./pkg/maps/...`，预期 exit 0（events.go 调用方此时参数不符会报错，下一步修；若想隔离可临时只 build types/fake，但建议直接进 Task 3 一起过）。

- [x] **Step 5: commit**

```bash
git add pkg/datapath/types/bandwidth.go pkg/datapath/linux/bandwidth/bandwidth.go pkg/datapath/fake/types/bandwidth.go
git commit -m "bandwidth: UpdateBandwidthLimit 接口与实现新增 request 参数"
```

---

## Task 3: events.go 解析 request 并经 UpdateBandwidthLimit 透传

**Files:**
- Modify: `pkg/endpoint/events.go`（`EndpointPolicyBandwidthEvent` 结构 + handler L230-270 + L267 调用）

**Interfaces:**
- Consumes: `UpdateBandwidthLimit(id, bps, request, prio)`（Task 2）。
- Produces: `EndpointPolicyBandwidthEvent` 新增 `bandwidthRequest string` 字段。

- [x] **Step 1: 写失败测试** — 若 events 有可单测入口则加；否则本 task 由编译 + Task 7 集成测试覆盖，跳到 Step 2。先查 `EndpointPolicyBandwidthEvent` 定义位置：`grep -n "EndpointPolicyBandwidthEvent" pkg/endpoint/events.go`。

- [x] **Step 2: 给事件结构新增字段** — 在 `EndpointPolicyBandwidthEvent` 定义处新增：

```go
	bandwidthRequest string
```

- [x] **Step 3: handler 解析 request** — 在 `events.go` handler 内（bps 解析之后，L264 附近）新增：

```go
	var requestBps uint64
	if ev.bandwidthRequest != "" {
		requestBps, err = bandwidth.GetBytesPerSec(ev.bandwidthRequest)
		if err != nil {
			e.getLogger().WithError(err).Debugf("failed to parse bandwidth request %q", ev.bandwidthRequest)
			requestBps = 0 // 解析失败按未配 request 处理，不阻断
			err = nil
		} else if requestBps > bps && bps != 0 {
			// request 超过 limit：不在此 clamp（控制器层 lower>limit 兜底），仅记录
			e.getLogger().Debugf("egress request %d 超过 limit %d，将由控制器钳制到 limit", requestBps, bps)
		}
	}
```

- [x] **Step 4: 透传到 UpdateBandwidthLimit** — 改 L267：

```go
		ev.bwm.UpdateBandwidthLimit(e.ID, bps, requestBps, uint32(prio))
```

- [x] **Step 5: 编译验证** — `go build ./pkg/endpoint/...`，预期 exit 0。

- [x] **Step 6: commit**

```bash
git add pkg/endpoint/events.go
git commit -m "endpoint: events 解析 egress request 注解并透传 UpdateBandwidthLimit"
```

---

## Task 4: UpdateBandwidthPolicy 新增 request 形参并读取注解

**Files:**
- Modify: `pkg/endpoint/policy.go:1092`（签名 + 构造 event）
- Modify: `pkg/endpoint/endpoint.go:1790`（传入 request 注解）
- Modify: `pkg/k8s/watchers/pod.go:506`（传入 request 注解）

**Interfaces:**
- Consumes: `EndpointPolicyBandwidthEvent.bandwidthRequest`（Task 3）。
- Produces: `UpdateBandwidthPolicy(bwm, bandwidthEgress, bandwidthRequest, priority string)`。

- [x] **Step 1: 改 UpdateBandwidthPolicy 签名 + 构造** — `pkg/endpoint/policy.go:1092`：

```go
func (e *Endpoint) UpdateBandwidthPolicy(bwm dptypes.BandwidthManager, bandwidthEgress, bandwidthRequest, priority string) {
	ch, err := e.eventQueue.Enqueue(eventqueue.NewEvent(&EndpointPolicyBandwidthEvent{
		bwm:              bwm,
		ep:               e,
		bandwidthEgress:  bandwidthEgress,
		bandwidthRequest: bandwidthRequest,
		priority:         priority,
	}))
	...
}
```

- [x] **Step 2: 改 endpoint.go 调用** — `pkg/endpoint/endpoint.go:1790`：

```go
	e.UpdateBandwidthPolicy(bwm,
		pod.Annotations[bandwidth.EgressBandwidth],
		pod.Annotations[bandwidth.EgressBandwidthRequest],
		pod.Annotations[bandwidth.Priority],
	)
```

- [x] **Step 3: 改 pod.go 调用** — `pkg/k8s/watchers/pod.go:506` 附近，传入 request 注解（查实际参数顺序后比照 egress 注解传法新增一行 `newK8sPod.Annotations[bandwidth.EgressBandwidthRequest]`）。

- [x] **Step 4: 编译验证** — `go build ./pkg/endpoint/... ./pkg/k8s/...`，预期 exit 0。

- [x] **Step 5: commit**

```bash
git add pkg/endpoint/policy.go pkg/endpoint/endpoint.go pkg/k8s/watchers/pod.go
git commit -m "endpoint/k8s: UpdateBandwidthPolicy 读取并透传 egress request 注解"
```

---

## Task 5: pod.go 注解变更检测纳入 request 注解

**Files:**
- Modify: `pkg/k8s/watchers/pod.go:432`（`annoChangedBandwidth`）

- [x] **Step 1: 改变更检测** — `pkg/k8s/watchers/pod.go:432`，把 request 注解加入检测列表：

```go
	annoChangedBandwidth := !k8s.AnnotationsEqual([]string{bandwidth.EgressBandwidth, bandwidth.EgressBandwidthRequest}, oldAnno, newAnno)
```

- [x] **Step 2: 编译验证** — `go build ./pkg/k8s/...`，预期 exit 0。

- [x] **Step 3: commit**

```bash
git add pkg/k8s/watchers/pod.go
git commit -m "k8s: egress request 注解变更触发带宽重配"
```

---

## Task 6: backlog 阈值可配 flag

**Files:**
- Modify: `pkg/datapath/types/bandwidth.go`（flag 常量、结构字段、Flags、Validate、Default）
- Modify: `pkg/datapath/linux/bandwidth/controller.go:170`（用配置值）
- Test: `pkg/datapath/types/bandwidth_test.go`

**Interfaces:**
- Produces: `BandwidthConfig.BacklogThresholdNS int`（默认 1000000）。

- [x] **Step 1: 写失败测试** — `bandwidth_test.go` 新增：

```go
func TestBacklogThresholdValidate(t *testing.T) {
	c := DefaultBandwidthConfig
	c.EnableBandwidthRequest = true
	require.Equal(t, 1000000, c.BacklogThresholdNS)
	require.NoError(t, c.Validate())
	c.BacklogThresholdNS = -1
	require.Error(t, c.Validate())
}
```

- [x] **Step 2: 运行确认失败** — `go test ./pkg/datapath/types/ -run TestBacklogThresholdValidate`，预期编译失败（字段不存在）。

- [x] **Step 3: 加 flag 常量** — `pkg/datapath/types/bandwidth.go` 常量区：

```go
	// BacklogThresholdNSFlag 是 EDT 积压需求判定主信号阈值（纳秒）。
	BacklogThresholdNSFlag = "bandwidth-backlog-threshold-ns"
```

- [x] **Step 4: 加结构字段**

```go
	// BacklogThresholdNS 是需求判定主信号阈值：t_last-now 超过该值视为想要更多带宽（纳秒，>=0）。
	BacklogThresholdNS int
```

- [x] **Step 5: 加 Flags 注册**

```go
	flags.Int(BacklogThresholdNSFlag, def.BacklogThresholdNS, "EDT backlog threshold in ns above which a pod is deemed to want more bandwidth")
```

- [x] **Step 6: 加 Validate 校验**（`EnableBandwidthRequest` 分支内）

```go
	if c.BacklogThresholdNS < 0 {
		return fmt.Errorf("--%s must be >= 0, got %d", BacklogThresholdNSFlag, c.BacklogThresholdNS)
	}
```

- [x] **Step 7: 加默认值** — `DefaultBandwidthConfig` 内：

```go
	BacklogThresholdNS:       1000000, // 1ms
```

- [x] **Step 8: controller.go 用配置值** — `pkg/datapath/linux/bandwidth/controller.go:170`：

```go
		BacklogThreshN: uint64(c.p.Config.BacklogThresholdNS),
```

- [x] **Step 9: 运行测试通过** — `go test ./pkg/datapath/types/ -run TestBacklogThresholdValidate`，预期 PASS。

- [x] **Step 10: commit**

```bash
git add pkg/datapath/types/bandwidth.go pkg/datapath/types/bandwidth_test.go pkg/datapath/linux/bandwidth/controller.go
git commit -m "bandwidth: backlog 阈值做成可配 flag（默认 1ms）替换硬编码 0"
```

---

## Task 7: 控制器把 limit==0 视为 capacity（C）

**Files:**
- Modify: `pkg/datapath/linux/bandwidth/controller.go:145-155`（`cycleInput` 组装）
- Test: `pkg/datapath/linux/bandwidth/controller_alloc_test.go` 或新增控制器输入测试

**Interfaces:**
- Consumes: `capacity`（已在 `reconcileCycle` 算出）。

- [x] **Step 1: 写失败测试** — 在 `controller_alloc_test.go` 新增一例：配 request>0、limit=capacity 的 pod 能拿到 >= request 的 eff（验证 limit=C 时 request 不被钳制到 0）：

```go
func TestAlloc_LimitEqualsCapacityHonorsRequest(t *testing.T) {
	cap := uint64(1_000_000)
	pods := []PodState{{Request: 300_000, Limit: cap, Observed: 0, BacklogNS: 2_000_000, CurrentEff: 0}}
	pr := AllocParams{Capacity: cap, BestEffortPct: 5, Alpha: 50, AlphaUp: 100, ReclaimCycles: 2, SaturatedPct: 90, BacklogThreshN: 1_000_000}
	out := AllocateEffBps(pods, pr)
	require.GreaterOrEqual(t, out[0], uint64(300_000))
}
```

- [x] **Step 2: 运行确认通过/失败** — `go test ./pkg/datapath/linux/bandwidth/ -run TestAlloc_LimitEqualsCapacityHonorsRequest`。这验证算法层在 limit=C 时正确（应已通过，确认基线）。

- [x] **Step 3: 改 cycleInput 组装** — `controller.go:145-155`，limit==0 视为 capacity：

```go
	for e := range c.p.EdtTable.All(txn) {
		o := observed[e.EndpointID]
		limit := e.BytesPerSecond
		if limit == 0 {
			// 未配 limit（egress 注解空）：spec 规定 limit 视为节点可分配带宽 C，
			// 否则配了 request 不配 limit 的 pod 会被 clamp 到 0、request 失效。
			limit = capacity
		}
		inputs = append(inputs, cycleInput{
			epID:       e.EndpointID,
			request:    e.Request,
			limit:      limit,
			sentBytes:  o.sentBytes,
			backlogNS:  o.tLast,
			currentEff: o.effBps,
		})
	}
```

- [x] **Step 4: 运行相关测试** — `go test ./pkg/datapath/linux/bandwidth/`，预期全 PASS。

- [x] **Step 5: commit**

```bash
git add pkg/datapath/linux/bandwidth/controller.go pkg/datapath/linux/bandwidth/controller_alloc_test.go
git commit -m "bandwidth: 控制器把未配 limit(=0) 视为节点容量 C，避免 request 被钳制"
```

---

## Task 8: 通路集成测试 + 全量构建回归

**Files:**
- Test: `pkg/maps/bwmap/bwmap_test.go` 或 `ops_privileged_test.go`（request 落入 map）

- [x] **Step 1: 通路断言** — 复用/扩展 Task 1 的测试，确认 `NewEdt(..., request, ...)` 经 `BinaryValue` 序列化后 `EdtInfo.Request` 为该值；仅配 limit（request=0）时 `EdtInfo.Request==0`。已有 `TestNewEdtSetsRequest` 覆盖核心，补一例 request=0：

```go
func TestNewEdtZeroRequestIsBestEffort(t *testing.T) {
	e := NewEdt(7, 1000, 0, 2)
	require.Equal(t, uint64(0), edtInfoFromEdt(e).Request)
}
```

- [x] **Step 2: 运行 bwmap 测试** — `go test ./pkg/maps/bwmap/`，预期 PASS。

- [x] **Step 3: 全量构建** — `go build ./pkg/datapath/... ./pkg/endpoint/... ./pkg/k8s/... ./pkg/maps/... ./daemon/...`，预期 exit 0。

- [x] **Step 4: 相关测试套件回归** — `go test ./pkg/datapath/linux/bandwidth/ ./pkg/maps/bwmap/ ./pkg/datapath/types/`，预期全 PASS。

- [x] **Step 5: commit**

```bash
git add pkg/maps/bwmap/bwmap_test.go
git commit -m "test: egress request 通路集成测试与回归"
```

---

## Self-Review

- **Spec coverage**：注解解析（Task 3）、通路落库（Task 1/2/4/8）、变更检测（Task 5）、limit=C 边界（Task 7）、backlog flag（Task 6）、解析失败降级（Task 3 Step 3）——delta spec 全部需求/场景有对应 task。
- **Placeholder**：无 TBD；Task 3 Step 1、Task 4 Step 3 涉及需查实际定义位置，已给出 grep 指令而非占位。
- **Type consistency**：`UpdateBandwidthLimit(id, bps, request, prio)`、`NewEdt(id, bps, request, prio)`、`UpdateBandwidthPolicy(bwm, egress, request, prio)`、`BacklogThresholdNS int` 跨 task 一致。

## 执行顺序

1 → 2 → 3 → 4 → 5（请求通路，依赖链顺序）；6、7（独立）可任意穿插；8 收口。
Task 2 编译在 Task 3 接通调用方后才整体绿，建议 2→3 连续执行。
