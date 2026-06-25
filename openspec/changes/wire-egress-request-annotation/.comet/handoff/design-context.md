# Comet Design Handoff

- Change: wire-egress-request-annotation
- Phase: design
- Mode: compact
- Context hash: a1d550372b7fe0483f5d0fc72a5b60603c5c00e9e7cc49cefe44d9a5f2efa878

Generated-by: comet-handoff.sh

OpenSpec remains the canonical capability spec. This handoff is a deterministic, source-traceable context pack, not an agent-authored summary.

## openspec/changes/wire-egress-request-annotation/proposal.md

- Source: openspec/changes/wire-egress-request-annotation/proposal.md
- Lines: 1-35
- SHA256: 1be8f45c7d9e737b217ea989892a809c42f895de79abf5164ca0e5579fd42af7

```md
## 为什么

`egress-bandwidth-request` 能力已经定义了基于 request 的带宽保证语义（最小保证速率 + 加权共享池），request 注解 `bandwidth.cilium.io/egress-request` 一直没有从控制面接入 `Table[Edt]` 和 `cilium_throttle` BPF map。没有接线，控制器的分配器就看不到 request 值，每个 pod 都表现为 best-effort，保证语义停留在纸面上。

本修改端到端打通这条链路：从 K8s watcher → endpoint policy → bandwidth manager → `Edt.Request` 字段 → `cilium_throttle` map，让每周期分配算法能实际执行 spec 定义的 `lower_i = request_i` 下限。

同时包含两个算法正确性依赖的前置条件：
- `BacklogThresholdNS` 做成可配 flag（默认 1ms），替换硬编码 0，使 EDT 积压需求信号不会被单包抖动淹没。
- 未配 `limit`（=0）在控制器内部视为节点容量 `C`，使只配 request 不配 limit 的 pod 不会被 clamp 到 `limit=0` 而失去保证。

## 变更内容

- **新 pod 注解接线**: `bandwidth.cilium.io/egress-request` 在 K8s pod watcher 中解析，经 `Endpoint.UpdateBandwidthPolicy` → `EndpointPolicyBandwidthEvent` → `BandwidthManager.UpdateBandwidthLimit(epID, limit, request, prio)` → `bwmap.NewEdt(epID, limit, request, prio)`。`Edt.Request` 字段现在写入 `cilium_throttle` BPF map value。
- **注解变更检测**: pod watcher 中的 `annoChangedBandwidth` 现在包含 request 注解，使得重应用 pod template（不改 limit）且 request 变化时触发控制器更新。
- **注解解析降级**: request 注解复用现有 `GetBytesPerSec` 解析器；解析失败时 request 降级为 0（best-effort），与现有 limit 失败行为一致——不 panic，记录 warn。
- **新 flag `--bandwidth-backlog-threshold-ns`**（默认 1,000,000 ns = 1ms）: `wantsMore()` 需求判定主信号使用的 EDT 积压阈值。替换硬编码的 `BacklogThreshN: 0`（该值使需求信号在实际上不可用）。
- **控制器中 `effectiveLimit(bps, capacity)`**: `bps == 0`（未配 limit）映射为 `capacity`，使只配 request 的 pod 能正常参与分配而不被 clamp 到 0。
- **Host endpoint 不变量**: host endpoint 的 `UpdateBandwidthLimit` 调用仍传 `request = 0`，host 保持 best-effort，不预留保证容量。
- **接口签名贯通**: `BandwidthManager.UpdateBandwidthLimit`、`Endpoint.UpdateBandwidthPolicy`、`EndpointPolicyBandwidthEvent`、`fake bandwidth manager` 均新增 `request` 参数，保持类型安全。
- **单测 + 集成测试**: `pkg/maps/bwmap/table_test.go` 覆盖 `NewEdt`/`UpdateBandwidthLimit` 写入 `Request != 0`；`pkg/datapath/types/bandwidth_test.go` 覆盖 flag 解析 & `Validate()`；`pkg/datapath/linux/bandwidth/controller_cycle_test.go` 覆盖 `effectiveLimit` 映射和可配置 `BacklogThreshN`。

## 能力

### 新增能力
- *（无 — 本修改不引入新的能力域）*

### 修改的能力
- `egress-bandwidth-request`: "Egress request 与 limit 配置" 需求新增端到端接线行为；新增需求覆盖 `bandwidth.cilium.io/egress-request` 注解解析/降级合约和可配置的 `--bandwidth-backlog-threshold-ns` flag。

## 影响

- **代码**: 15 个文件，涉及 `pkg/datapath/{types,linux/bandwidth,fake/types}`、`pkg/endpoint`、`pkg/k8s/watchers`、`pkg/maps/bwmap`。所有更新签名的调用方原子更新。
- **API**: `BandwidthManager` 接口签名新增 `request`（接口断裂）。仅内部使用；`cilium-agent` flag 除新增 `--bandwidth-backlog-threshold-ns` 外不变。
- **数据面**: `cilium_throttle` BPF map value 已有 `request` 字段（u64 at offset 40），由前期 `egress-bandwidth-request` 能力工作预留——无需 BPF 程序改动。
- **行为**: 只配 `bandwidth.cilium.io/egress-request` 的 pod 现在在控制器内有效 clamp 到 `C`（节点容量），而非 `0`，恢复 spec 的保证语义。
- **向后兼容**: 只配 `kubernetes.io/egress-bandwidth` 的现有 pod 无行为变化（`request` 保持 0，需求信号使用可配阈值替代硬编码 0 —— 严格更严，不会更松）。```

## openspec/changes/wire-egress-request-annotation/design.md

- Source: openspec/changes/wire-egress-request-annotation/design.md
- Lines: 1-37
- SHA256: a4835bb9caf2c798f1418488d38c73edd7cdb50826949e11903b117b0e3c6974

```md
## 上下文

`egress-bandwidth-request` 能力增加了 `bandwidth.cilium.io/egress-request` 注解用于表达每个 pod 的最小 egress 带宽保证。K8s watcher、endpoint policy、bandwidth manager 和 `Edt` statedb table 已有 `Request` 字段的数据模型，分配器（`allocateEffBps`）已实现保证语义（request 作为下限、闲置 request 借用、争用时加权共享、借出/回收的四象限收敛）。但是 **控制面从注解到 statedb 的接线不完整**，导致 `Request` 在分配器输入时始终为 0。

两个次要缺口阻止分配器正确工作（即使 Request 已填充）：
1. `BacklogThreshN`（`wantsMore()` 的 EDT 积少主需求信号）硬编码为 0，信号在每个包上都触发，分配器持续在所有 pod 间共享借用池。
2. 控制器未将 `limit=0`（未注解 limit）映射为节点容量 `C`，只配 request 注解的 pod 会被 clamp 到 `limit=0`，保证失效。

## 目标 / 非目标

**目标：**
- 将 `bandwidth.cilium.io/egress-request` 注解端到端接入 `Edt.Request` → `cilium_throttle` BPF map，类型安全接线
- `BacklogThresholdNS` 做成可配（flag 驱动，默认 1ms），使需求信号有效
- 控制器中未配 limit（`=0`）视为 `C`，使只配 request 注解的 pod 正确工作
- Host endpoint 保持 best-effort（request=0）
- 全部现有测试通过，新测试覆盖注解路径和控制器映射

**非目标：**
- BPF 程序改造 — `cilium_throttle` map value 已有 `request` 字段（offset 40），数据面分配器已通过 `info->request` 读取 `lower_i = request_i`
- request 注解的准入控制或验证 webhook — 由现有解析器处理
- 基于带宽的抢占或 pod 驱逐 — 分配器仅管理带宽天花板，不涉及调度

## 设计决策

1. **复用注解解析器，不新建**: request 注解通过 `egress-bandwidth` 使用的同一 `GetBytesPerSec(annotation string)` 解析，该函数封装了 `resource.ParseQuantity`。避免代码重复，代价是共享相同的格式约束和错误处理。解析失败时 `request=0`（best-effort 降级），与现有 limit 解析失败行为一致。

2. **接口类型安全优于动态类型**: `BandwidthManager.UpdateBandwidthLimit`、`Endpoint.UpdateBandwidthPolicy` 及所有中间类型增加具体 `request uint64` 参数，而非从并行注解缓存中读取。保证编译器捕获所有调用方缺口，使接线流程在代码审查时可追踪。

3. **`effectiveLimit` 在控制器周期计算而不是注解摄入时计算**: `effectiveLimit(bps, capacity)` 在 `reconcileCycle()` 内将 0 映射为 `capacity`，而非在 `NewEdt()` 时。这让控制器能响应 `C` 变化（链路速率波动）而无需重应用 pod 注解。替代方案——在摄入时将 `capacity` 写入 `BytesPerSecond`——会将值冻结在摄入时刻，需要额外的重同步逻辑。

4. **`BacklogThresholdNS` 默认值 = 1ms（1,000,000 ns）**: 控制周期是 200ms；1ms 阈值过滤单包 EDT 抖动（1500 字节包在 1 Gbps 下增加约 12 μs 延迟，10 Mbps 下增加约 1.2 ms），同时真正积压的 pod 的 `wantsMore` 检测应在一个周期内触发。0 会使每个非空闲 pod 都显示为"积压"，因为即便最小的 EDT 重新调度也会产生非零的 `t_last - now`。

## 风险 / 权衡

- **[风险] `BacklogThresholdNS` 过低** → 算法将中速率 pod 视为"想要更多"并超额分配借用池。**缓解**：默认 1ms 约是线速下控制周期的 80 倍；操作员可根据 metrics 观察到的震荡情况提高阈值。
- **[风险] `BacklogThresholdNS` 过高** → 真正积压的小流量 pod 可能在一个控制周期内未触发 `wantsMore()`。**缓解**：算法同时使用辅助饱和信号（`Observed ≥ β% × CurrentEff`），因此即使 EDT 积压低于阈值，压在自身天花板上的 pod 仍能参与借用。
- **[风险] `BandwidthManager` 接口断裂**: 在接口签名中增加 `request` 是源码级断裂。**缓解**：`fake` manager 在同一提交中更新，所有树内调用方原子迁移。接口的第三方消费者（如有）需要相应更新。
- **[权衡] Host endpoint 硬编码 `request=0`**: host 理论上可以获得带宽预留，但没有注解机制且无已知使用场景。保持 best-effort 避免控制流复杂化。```

## openspec/changes/wire-egress-request-annotation/tasks.md

- Source: openspec/changes/wire-egress-request-annotation/tasks.md
- Lines: 1-30
- SHA256: e6e569b389296a66dfaadee7fba6ee6a0a5a9a2710138c1ff6267b2e4516a707

```md
# Implementation Tasks

> 注意：backlog flag 默认值、request>limit 是否在注解层 clamp 等细节将在 `/comet-design` 的 brainstorming/Design Doc 中最终确定，本任务列表可能据此细化。

## 1. request 透传签名贯通

- [x] 1.1 `pkg/maps/bwmap/table.go`：`NewEdt` 签名新增 request 参数，写入 `Edt.Request`；同步全部调用方
- [x] 1.2 `pkg/datapath/types/bandwidth.go`：`BandwidthManager.UpdateBandwidthLimit` 接口签名新增 request 参数
- [x] 1.3 `pkg/datapath/linux/bandwidth/bandwidth.go`：`manager.UpdateBandwidthLimit` 实现同步新签名，`NewEdt` 调用传入 request（host endpoint 仍为 0）
- [x] 1.4 `pkg/datapath/fake/types/bandwidth.go`：fake 实现同步新签名
- [x] 1.5 `pkg/endpoint/policy.go`：`UpdateBandwidthPolicy` 签名新增 request 参数，透传给 `EndpointPolicyBandwidthEvent`
- [x] 1.6 `pkg/endpoint/events.go`：`EndpointPolicyBandwidthEvent` 解析 request 注解值并传入 `UpdateBandwidthLimit`

## 2. request 注解读取与解析

- [x] 2.1 `pkg/endpoint/endpoint.go`：从 `pod.Annotations[bandwidth.EgressBandwidthRequest]` 读取并传入 `UpdateBandwidthPolicy`
- [x] 2.2 `pkg/k8s/watchers/pod.go`：读取 request 注解传入 `UpdateBandwidthPolicy`，并把 request 注解纳入 `annoChangedBandwidth` 变更检测
- [x] 2.3 request 注解值解析复用 `GetBytesPerSec`；解析失败按现有 limit 失败方式降级（记录、不 panic）

## 3. backlog 阈值可配 flag

- [x] 3.1 `pkg/datapath/types/bandwidth.go`：新增 `BacklogThresholdNS` 配置项 + flag 定义 + 默认值 + `Validate()` 范围校验
- [x] 3.2 `pkg/datapath/linux/bandwidth/controller.go`：用 `Config.BacklogThresholdNS` 替换硬编码的 `BacklogThreshN: 0`

## 4. 测试与验证

- [x] 4.1 单测：request 注解解析（合法值、非法值降级、缺失为 0）
- [x] 4.2 单测：`Edt.Request` 经 `NewEdt`/`UpdateBandwidthLimit` 正确落入 `cilium_throttle` entry（request 非 0）；仅配 limit 时 Request=0 行为同 best-effort
- [x] 4.3 单测：backlog flag 解析与范围校验；controller 使用配置值判定 `wantsMore`
- [x] 4.4 全量构建 `go build ./...`，跑 `pkg/datapath/linux/bandwidth`、`pkg/maps/bwmap`、`pkg/endpoint`、`pkg/datapath/types`、`pkg/k8s/watchers` 相关测试套件，确认全绿无回归
```

