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
- **向后兼容**: 只配 `kubernetes.io/egress-bandwidth` 的现有 pod 无行为变化（`request` 保持 0，需求信号使用可配阈值替代硬编码 0 —— 严格更严，不会更松）。