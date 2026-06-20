## Why

节点带宽控制器（`pkg/datapath/linux/bandwidth/controller.go`）在已归档特性 `edt-bandwidth-request-guarantee` 的 DFX 评审中暴露两处可靠性/运维缺陷：

- **S3（运维）**：C 链路速率探测失败时（虚拟网卡/绑定口长期返回 -1），`reconcileCycle` 每个控制周期（默认 200ms）都打一条 Warn 日志，长期运行会日志刷屏（每秒 5 条），淹没真正有价值的日志。
- **R4（可靠性）**：当某 pod 的 `sent_bytes` 计数回退（entry 重建/pod 重启/计数重置）导致本周期 `observed=0` 时，借用池计算 `pool += request - observed` 会把该 pod 的**整份 request 误判为闲置可借出**，实际它可能正在满速发送。这会在 entry 重建周期造成一次过度借用，短暂违反 request 保证。

## What Changes

- **S3 修复**：探测失败日志改为状态变化时才记录——连续失败只在「首次失败」和「恢复成功」时各打一条日志，中间周期静默（失败计数已有 `probe_failures_total` metric 覆盖）。
- **R4 修复**：区分「observed 真实为 0（空闲）」与「observed 不可用（计数回退）」。计数回退的 request pod 不计入闲置 request 借出池，避免把正在使用的 request 误借。

## Capabilities

### New Capabilities
<!-- 无新增 capability，纯行为修复 -->

### Modified Capabilities
<!-- 不改变 egress-bandwidth-request 的 spec 级验收场景（借用/收回/防饿死的对外行为不变），仅修正实现的边界处理与日志行为。无需 delta spec。 -->

## Impact

- `pkg/datapath/linux/bandwidth/controller.go`：探测失败日志退避（记录上一周期探测状态）。
- `pkg/datapath/linux/bandwidth/controller_cycle.go` / `controller_alloc.go`：把「速率不可用」信号传递到借用池计算，回退 pod 不计入闲置 request。
- 无接口变更、无新 public API、无架构调整。≤3 文件。
