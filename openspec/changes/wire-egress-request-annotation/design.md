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
- **[权衡] Host endpoint 硬编码 `request=0`**: host 理论上可以获得带宽预留，但没有注解机制且无已知使用场景。保持 best-effort 避免控制流复杂化。