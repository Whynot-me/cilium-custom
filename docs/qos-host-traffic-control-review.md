# Host 流量管控方案评审

> 评审日期：2026-09-05  
> 评审对象：`qos host流量管控方案.md` 及当前项目中的 EDT/Bandwidth Manager 实现  
> 评审基线：当前分支 `feature/20260620/edt-bandwidth-request-guarantee`，重点参考提交 `e7da4a07c8`

## 1. 结论摘要

方案的目标是取消 host 静态预留，将 host 作为特殊 endpoint 纳入 request 保证、空闲借用和 reclaim，使 host 空闲时带宽可被 Pod 使用，host 突发时能够收回保证带宽。

该目标在**控制算法层面可行**，因为项目已经具备按 endpoint 分配 `eff_bps` 的数据结构和控制循环。但在物理网卡 egress 上使用 `aggregate == 0 && tstamp 未设置` 识别 host 流量，不能作为生产实现依据。

| 评估项 | 结论 |
| --- | --- |
| host 进入动态借用池 | 方向可行 |
| 复用 `AllocateEffBps` | 基本可行，但需补齐 host entry 生命周期和容量约束 |
| `aggregate == 0` 识别 host | 不可靠，不能直接上线 |
| `tstamp` 作为来源判断 | 不成立，只能用于避免部分重复 pacing |
| request 严格保证 | 仅在容量、观测和更新链路正常时成立 |
| `fraction` 直接提高到 1.0 | 不建议 |
| 现状直接灰度 | 不建议，应先做显式 provenance 和只观测验证 |

推荐落地顺序：

```text
显式来源标记
    -> 只观测验证流量组成
    -> 控制器 fail-safe
    -> 修复 entry 生命周期和并发更新
    -> 注入独立 host pseudo endpoint
    -> 小流量 pacing 灰度
    -> 根据链路实测逐步提高 capacity fraction
```

## 2. 当前项目实现概况

### 2.1 普通 Pod 的 EDT 路径

1. `cil_from_container()` 在 [bpf/bpf_lxc.c:1500-1555](../bpf/bpf_lxc.c#L1500-L1555) 为 IPv4/IPv6 流量设置 `LXC_ID`，并调用 `edt_sched_departure()`。
2. [bpf/lib/edt.h:24-40](../bpf/lib/edt.h#L24-L40) 使用 `ctx->queue_mapping` 暂存 aggregate。
3. [bpf/lib/edt.h:57-62](../bpf/lib/edt.h#L57-L62) 读取 aggregate 后会清零 `queue_mapping`。
4. [pkg/datapath/linux/bandwidth/controller.go:149-181](../pkg/datapath/linux/bandwidth/controller.go#L149-L181) 从 BPF map 读取观测、组装 endpoint 输入并执行控制算法。
5. [pkg/datapath/linux/bandwidth/controller.go:183-200](../pkg/datapath/linux/bandwidth/controller.go#L183-L200) 将新的 `eff_bps` 写回 StateDB，由 reconciler 同步到 `cilium_throttle`。

因此，新增一个**已明确分类的特殊 aggregate**，从控制器数据结构角度不需要重写核心分配算法。

### 2.2 当前 host 流量行为

`cil_from_host()` 在 [bpf/bpf_host.c:1336-1404](../bpf/bpf_host.c#L1336-L1404) 中明确执行：

```c
edt_set_aggregate(ctx, 0);
```

当前物理设备 egress 的 pacing 位于 [bpf/bpf_host.c:1578-1588](../bpf/bpf_host.c#L1578-L1588)。因此 host 流量当前通常不带有效 aggregate，`edt_sched_departure()` 会直接放行，形成“静态容量账面预留、host 数据面不受 EDT 限制”的现状。

### 2.3 当前控制器和 entry 机制

`cilium_throttle` 的 value 同时包含控制面字段和数据面字段，见 [pkg/maps/bwmap/bwmap.go:37-53](../pkg/maps/bwmap/bwmap.go#L37-L53)：

- 控制面：`bps`、`eff_bps`、`request`、`prio`、`t_horizon_drop`；
- 数据面：`t_last`、`sent_bytes`。

[pkg/maps/bwmap/ops.go:40-49](../pkg/maps/bwmap/ops.go#L40-L49) 已通过 read-modify-write 保护 `t_last` 和 `sent_bytes` 不被普通更新清零，但这不是无并发窗口的原子更新。

当前 `UpdateBandwidthLimit()` 会在 [pkg/datapath/linux/bandwidth/bandwidth.go:88-109](../pkg/datapath/linux/bandwidth/bandwidth.go#L88-L109) 的 Pod 带宽更新事件中懒创建 host entry。该 entry 当前是：

```text
Bps     = 0
Request = 0
Prio    = GuaranteedQoSDefaultPriority
```

由于 [pkg/datapath/linux/bandwidth/controller.go:219-227](../pkg/datapath/linux/bandwidth/controller.go#L219-L227) 将 `bps == 0` 转成 `limit == capacity`，但 `request == 0`，它实际是一个 best-effort/大 limit entry，并不是方案要求的 host request 保证 entry。

## 3. 方案中可行的部分

### 3.1 将 host 纳入 request/borrow/reclaim 算法

[pkg/datapath/linux/bandwidth/controller_alloc.go:112-154](../pkg/datapath/linux/bandwidth/controller_alloc.go#L112-L154) 已将 request 作为 lower bound，并根据 capacity 计算借用池。host 作为特殊参与者时，可以复用：

- request 下限；
- limit 上限；
- 空闲 request 借出；
- borrower 按权重分配；
- request 恢复时 reclaim；
- idle hysteresis。

这比继续维护独立的 host 静态预留逻辑更一致，也更容易统一监控和调参。

### 3.2 host request 和 limit 的语义

建议 host pseudo endpoint 明确为：

```text
request = HostRequestBytes
limit   = NodeCapacityBytes / detected capacity
aggregate = HOST_EDT_AGGREGATE
```

必须满足：

```text
HostRequestBytes + sum(PodRequestBytes) <= capacity
```

如果 request 总量超过 capacity，任何算法都无法同时满足全部保证，必须报错、告警或进入明确的降级语义，不能继续对外宣称严格 guarantee。

### 3.3 复用 `eff_bps` 控制面模型

`eff_bps` 为非零时由 [bpf/lib/edt.h:65-70](../bpf/lib/edt.h#L65-L70) 作为实际 pacing rate。控制器只需更新 host entry 的 `eff_bps`，不需要另行设计 host 限速机制。

## 4. 最大风险：不能用 aggregate=0 推断 host 来源

### 4.1 零 aggregate 不是 host 的唯一标识

方案建议在物理 egress 上做如下 fallback：

```c
if (!aggregate && !tstamp)
    aggregate = HOST_EDT_AGGREGATE;
```

但项目中 `aggregate == 0` 只表示“当前没有可消费的 aggregate”，不表示“来源一定是 host”。至少以下流量可能到达物理出口时表现为 zero aggregate：

```text
host namespace 流量
未配置带宽的普通 Pod 流量
NodePort / DSR / NAT 转发流量
L7 proxy 流量
health probe
部分 overlay / redirect / recirculation 流量
```

### 4.2 aggregate 会被消费、清零或主动丢弃

[ bpf/lib/edt.h:57-62 ](../bpf/lib/edt.h#L57-L62) 的 `edt_get_aggregate()` 读取后会清零 `queue_mapping`。如果 aggregate 对应 entry 不存在、`bps/eff_bps` 为 0，或中间逻辑主动调用 `edt_set_aggregate(ctx, 0)`，包到达物理 egress 时仍可能已经看不到原始 aggregate。

`queue_mapping` 还可能被内核用于 TX queue hint。项目在 [bpf/bpf_lxc.c:1507-1517](../bpf/bpf_lxc.c#L1507-L1517) 专门将其清零以规避 veth queue mapping 问题，因此不能把它当作全路径持久的 provenance 字段。

### 4.3 NodePort 和转发流量会被误归类

NodePort 相关代码在多个路径主动清零 aggregate，例如：

- [bpf/lib/nodeport.h:998-1001](../bpf/lib/nodeport.h#L998-L1001)
- [bpf/lib/nodeport.h:1068-1070](../bpf/lib/nodeport.h#L1068-L1070)
- [bpf/lib/nodeport.h:1326-1350](../bpf/lib/nodeport.h#L1326-L1350)
- [bpf/lib/nodeport.h:2278-2282](../bpf/lib/nodeport.h#L2278-L2282)
- [bpf/lib/nodeport.h:2364-2367](../bpf/lib/nodeport.h#L2364-L2367)
- [bpf/lib/nodeport.h:2588-2591](../bpf/lib/nodeport.h#L2588-L2591)
- [bpf/lib/nodeport.h:2669-2688](../bpf/lib/nodeport.h#L2669-L2688)

外部请求经 NodePort 转发到远端 backend 时并不是 host 流量，但可能以 zero aggregate 到达物理出口。fallback 会使其被计入 host `sent_bytes`、消耗 host pacing budget、受到 host request/limit 约束并污染 host 需求反馈。

### 4.4 已受管 Pod 的来源标记可能在 EDT 后丢失

这里需要区分“控制器如何分配带宽”和“物理 egress 如何识别来源”两个问题。

对于未配置 request 的 best-effort Pod，Request 字段保持为 0；但在当前算法中，这不等于它没有最低分配或没有带宽上限：

- 未配置 limit 时，effectiveLimit(0, capacity) 将有效 limit 设为节点 capacity；
- request=0 时，算法在 [controller_alloc.go:112-143](../pkg/datapath/linux/bandwidth/controller_alloc.go#L112-L143) 按 BestEffortFloorPct 计算 best-effort floor，并将该 floor 作为 lower bound；从功能效果看，这就是 best-effort Pod 的最低分配，但不会把 Edt.Request 字段改写成 floor；
- controller 接管后会写入正的 eff_bps，因此数据面使用动态 ceiling，而不是把 bps=0 当成不限速。

因此，原先把 best-effort Pod 描述为“没有 entry/没有带宽语义”是不准确的。当前事件处理逻辑会将没有带宽注解的 Pod 以 bps=0、request=0 的形式交给 bandwidth manager；其有效 limit 和 best-effort floor 由 controller 进一步计算。

但这不改变 provenance 风险：Pod 在 [bpf/bpf_lxc.c:1531-1555](../bpf/bpf_lxc.c#L1531-L1555) 中先设置 aggregate，随后 [bpf/lib/edt.h:57-62](../bpf/lib/edt.h#L57-L62) 的 edt_get_aggregate() 会将 queue_mapping 清零。即使该 Pod 已有有效的 best-effort floor 和正的 eff_bps，当本次包的 EDT departure 不需要向未来延迟时，edt_sched_departure() 也可能不设置 ctx->tstamp，而原始 aggregate 已经被消费。此时 Pod 包仍可能在物理 egress 呈现为：

```text
aggregate == 0
 tstamp == 0
```

如果在物理 egress 对所有 zero aggregate 且没有有效未来 timestamp 的包做 host fallback，就会把这类 Pod 误纳入 host aggregate。这里的错误是来源分类错误，不是 best-effort floor、limit 或 eff_bps 计算错误。

增加 edt_peek_aggregate() 只能避免某些“读取即清除”的问题，无法恢复已经丢失的来源信息；要解决问题仍需要显式 provenance。

### 4.5 tstamp 不能承担来源识别职责

当前 [bpf/bpf_host.c:1579-1581](../bpf/bpf_host.c#L1579-L1581) 和 [bpf/bpf_overlay.c:845-849](../bpf/bpf_overlay.c#L845-L849) 的 timestamp guard 用于避免 LXC/overlay 端重复 pacing。这是合理的重复计费防护，但不能回答“包来自 host 还是 Pod”：

- 某些 netns、redirect、封装或内核路径可能清除 timestamp；
- 应用可能通过 `SO_TXTIME` 设置时间戳；
- timestamp 过期后仍然存在，但不再表示来源；
- host 和 Pod 都可能没有 timestamp。

应将 `tstamp` 限定为 duplicate-pacing 机制的一部分，不应将其作为 provenance 信号。

## 5. 可靠性风险

### 5.1 map dump 失败可能导致错误借出 request

[pkg/datapath/linux/bandwidth/controller.go:130-147](../pkg/datapath/linux/bandwidth/controller.go#L130-L147) 在 BPF map dump 失败时保持空的 `observed`，但仍继续 allocation。[controller_cycle.go:41-67](../pkg/datapath/linux/bandwidth/controller_cycle.go#L41-L67) 对没有历史记录的 endpoint 按 0 速率处理，可能造成：

```text
map dump 失败
    -> endpoint 被视为 observed=0
    -> request endpoint 被误判为空闲
    -> idle request 被借给其他 endpoint
    -> request guarantee 被破坏
```

建议：观测成功且完整时正常分配；观测失败时保留上一周期 `eff_bps`、禁止新的 idle lending、不降低 request endpoint 保障，并记录错误指标和限频日志。

### 5.2 controller 重启后的首周期缺少采样基线

[controller_cycle.go:18-30](../pkg/datapath/linux/bandwidth/controller_cycle.go#L18-L30) 的 `prevBytes` 只存于进程内存。controller 重启后首周期没有历史计数，活跃 request endpoint 可能被误判为空闲。

建议采用两阶段启动：第一个周期只建立 `sent_bytes` 基线；第二个周期开始计算速率，但暂不借出无法确认状态的 idle request；之后再恢复完整动态借用。

### 5.3 request-only endpoint 删除路径需要修复

[pkg/endpoint/bpf.go:887-890](../pkg/endpoint/bpf.go#L887-L890) 的删除条件与 `bps` 相关。如果 endpoint 只有 request、没有 limit，即 `bps=0、request>0`，删除时可能不会清理对应 `EdtTable`/BPF entry。新增 host pseudo endpoint 后，应建立独立、显式的生命周期管理，不应依赖普通 Pod 更新/删除事件。

### 5.4 跨周期状态清理存在 ID churn 风险

[controller_cycle.go:76-93](../pkg/datapath/linux/bandwidth/controller_cycle.go#L76-L93) 需要确保“删除一个 endpoint、同时新增一个 endpoint”时旧 ID 的 `prevBytes` 和 `lastLentIdle` 被清理，不能只依赖 entry 数量比较。`forget()` 位于 [controller_cycle.go:97-101](../pkg/datapath/linux/bandwidth/controller_cycle.go#L97-L101)，需要确认生产生命周期是否可靠调用。

### 5.5 RMW 不能完全消除数据面并发覆盖

[pkg/maps/bwmap/ops.go:40-49](../pkg/maps/bwmap/ops.go#L40-L49) 的 read-modify-write 能避免一般更新把计数清零，但仍存在 Lookup 与 Update 之间的数据面更新被覆盖的窗口。若 Lookup 出错，当前逻辑还可能继续用零值字段写回。更稳妥的长期方向是把控制面配置和数据面计数拆到不同 map；短期至少应对非“map 不存在”的 Lookup 错误直接失败并重试。

### 5.6 EDT 的 t_last 更新不是并发原子预约

[bpf/lib/edt.h:73-91](../bpf/lib/edt.h#L73-L91) 采用普通读取和 `WRITE_ONCE` 写入 `t_last`。多个 CPU 对同一 aggregate 并发发包时可能基于相同旧值计算 departure time，互相覆盖预约结果，甚至较旧结果覆盖较新结果。因此当前 EDT 更适合作为近似 pacing，不能承诺严格的瞬时带宽上限。

### 5.7 map 观测不是周期快照

controller 的 `DumpWithCallback()` 在 [controller.go:130-143](../pkg/datapath/linux/bandwidth/controller.go#L130-L143) 读取 map 时，BPF CPU 仍可能更新 `sent_bytes` 和 `t_last`。各 endpoint 样本可能来自不同时间点。反馈控制可以接受这种近似，但必须允许采样误差，对缺失、回退和异常样本采用保守策略，并暴露采样完整性指标。

## 6. 算法和配置风险

### 6.1 request guarantee 的前提必须显式校验

分配算法在 [controller_alloc.go:133-154](../pkg/datapath/linux/bandwidth/controller_alloc.go#L133-L154) 计算 lower bound 和 borrow pool。只有 `sum(all request lower bounds) <= capacity` 时才有能力满足所有 request。应增加 request 总和超 capacity 的告警或配置拒绝、host request 超 capacity 校验、实际 `eff_bps < request` 的 deficit metric，以及 host request 的 reclaim 次数、持续时间和最大恢复延迟指标。

### 6.2 priority 不参与控制器分配权重

方案建议给 host 设置更高 `prio`，但当前 `AllocateEffBps()` 的权重只使用 request；`Prio` 主要在 [bpf/lib/edt.h:99-103](../bpf/lib/edt.h#L99-L103) 转换为 skb priority，影响 FQ/qdisc 分类。因此 priority 可以影响发包调度分类，但不会自动提高 controller 的 request-weighted 分配份额。如需提高控制器层面的 host 优先级，必须显式扩展算法。

### 6.3 需求阈值和注释存在不一致

当前 [controller_alloc.go:80-85](../pkg/datapath/linux/bandwidth/controller_alloc.go#L80-L85) 只使用 `BacklogNS`，不再使用 `Observed >= SaturatedPct * CurrentEff` 的辅助信号。这有助于避免 TCP 重传造成的误判，但 `SaturatedPct` 仍保留在配置结构体和 flag 中，容易造成运维误解。配置注释描述的 backlog threshold 与实际默认值也需要统一；当前默认值为 1ms，可能对短 burst 较敏感。host 控制面、日志、镜像拉取等流量模式不同，不能直接照搬 Pod 压测参数。

### 6.4 `fraction` 不是实际可用吞吐的严格表达

[capacity.go](../pkg/datapath/linux/bandwidth/capacity.go) 基于设备速率和 fraction 计算节点容量。仍需考虑多 NIC 简单相加不一定等于共同出口瓶颈、bonding/bridge 成员重复计数、驱动 speed 不等于可持续吞吐、动态速率设备、VXLAN/Geneve/IPsec 外层开销、ARP/健康检查及其他不经过 EDT 的路径，以及 LXC 端和物理出口的计费长度差异。

因此 `fraction=1.0` 的前提——所有出口流量均被正确分类和计费、所有开销均已纳入——当前尚未证明。建议初期保留 0.8–0.95 的安全余量，使用物理 NIC 计数、应用吞吐、FQ drop、重传率和延迟逐步校准。

## 7. 配置和部署完整性

方案依赖的 request controller 参数包括：

```text
enable-bandwidth-request
bandwidth-node-capacity-bytes
node-bandwidth-fraction
bandwidth-control-period-ms
bandwidth-best-effort-floor-percent
bandwidth-converge-alpha-percent
bandwidth-converge-alpha-up-percent
bandwidth-reclaim-cycles
bandwidth-backlog-threshold-ns
bandwidth-idle-hysteresis-percent
```

当前代码在 [pkg/datapath/types/bandwidth.go:96-110](../pkg/datapath/types/bandwidth.go#L96-L110) 定义了这些 flag，但 Helm values/template 需要逐项核查。当前 [install/kubernetes/cilium/values.yaml:413-420](../install/kubernetes/cilium/values.yaml#L413-L420) 主要暴露 `bandwidthManager.enabled` 和 `bbr`，ConfigMap template 也主要渲染基础 bandwidth manager 开关。

生产落地前必须补齐：

- Helm values；
- values schema；
- ConfigMap template；
- `cilium-agent` 命令行文档；
- 默认值和版本兼容说明；
- 配置关闭后的 entry 清理行为；
- 滚动升级和回滚行为。

已有验证文档还需要与实现重新对齐：

- [docs/qos-request-verification-guide.md](qos-request-verification-guide.md) 应明确 managed endpoint 数量是否包含 host entry；
- 文档预期的 cycle 日志需要确认代码是否实际输出；
- 文档中的 ConfigMap 示例必须确保 Helm 能真正生成对应参数。

## 8. 推荐落地步骤

### 阶段一：只观测，不对 zero aggregate pacing

先增加来源分类观测，但不要将 zero aggregate fallback 到 host aggregate。建议至少区分：

```text
host candidate bytes
aggregate-zero bytes
already-paced bytes
明确 Pod aggregate bytes
NodePort / proxy / health candidate bytes
unknown provenance bytes
```

并与物理 NIC 计数、`cilium_throttle` 的 `sent_bytes`、pwru/tcpdump、Pod 发送统计及 NodePort/egress gateway/health/L7 proxy 流量对照。

验收目标是确认：

```text
host candidate 是否只包含 host 流量
host 流量是否存在漏计
Pod/NodePort/proxy/health 是否被混入
内层和外层字节口径是否一致
```

### 阶段二：引入显式 provenance

在来源明确的位置设置 host 标识，而不是在物理出口用负向条件推断：

```text
明确来自 host namespace -> 设置 HOST provenance
明确来自 Pod           -> 保留 Pod aggregate/provenance
NodePort/proxy/health   -> 按真实来源显式标记
物理 egress             -> 只消费明确的 HOST 标记
```

逐项验证 provenance 在 tail call、redirect、netns 切换、VXLAN/Geneve、WireGuard、NodePort/NAT、host firewall、L7 proxy 和加密路径中的保留或清除语义。如果复用 `queue_mapping`，必须证明它不会与 TX queue hint 冲突，也不会因 EDT 消费而提前丢失；否则应使用独立 skb metadata/mark。

### 阶段三：独立管理 host pseudo endpoint

将以下概念分开：

```text
真实 host endpoint ID
host pseudo bandwidth entry
HOST_EDT_AGGREGATE
```

host pseudo entry 应具备独立初始化、`HostRequestBytes`、`limit=capacity` 或明确 host limit、独立 priority、独立 metrics、启动采样基线、显式删除/关闭清理，以及与真实 endpoint ID 的冲突保护。

当前 host endpoint 默认 ID 为 `0xffff`，见 [pkg/node/host_endpoint.go:6-21](../pkg/node/host_endpoint.go#L6-L21)。建议不要默认将 Cilium host endpoint ID 与 EDT aggregate 概念绑定。

### 阶段四：控制器 fail-safe

必须满足：

```text
观测正常       -> 动态借用
map dump 失败  -> 保留上次 eff_bps，禁止新增 idle lending
map entry 重建 -> 重新建立基线
写回 Lookup 异常 -> 不用零值覆盖数据面字段
request 超容量 -> 告警或拒绝，不静默承诺保证
```

### 阶段五：灰度和逐步提高容量

灰度期间观察 host 实际吞吐、host request/eff_bps、Pod request/eff_bps、host sent_bytes、host backlog、物理 NIC bytes、FQ horizon drops、TCP retransmission、p99 latency、controller CPU 和 map dump 开销。只有 host 分类、字节口径和 request deficit 稳定后，才逐步提高 fraction。

## 9. 最低验收矩阵

### 9.1 数据面路径

| 场景 | 验证目标 |
| --- | --- |
| host -> external | host 能受 request/limit 控制 |
| host -> Pod | 来源标记正确，返回路径不重复计费 |
| Pod -> external | Pod 与 host aggregate 不混淆 |
| Pod -> remote Pod | LXC/overlay 不重复 pacing |
| Pod -> NodePort/DSR | 转发流量不归入 host |
| egress gateway | source identity 和 provenance 正确 |
| L7 proxy | proxy 生成/转发流量分类明确 |
| health probe | 是否纳入及预算归属明确 |
| VXLAN/Geneve | 内层和外层只计一次 |
| native routing | 不依赖 tunnel 才能分类 |
| `SO_TXTIME` | 应用 timestamp 不被当成 provenance |
| aggregate 清零路径 | zero aggregate 不触发 host fallback |

### 9.2 控制器

| 场景 | 验证目标 |
| --- | --- |
| host request/limit/priority | 字段同步到 StateDB 和 BPF map |
| host entry 初始化/删除 | 不依赖 Pod 事件，无 stale entry |
| request-only endpoint 删除 | entry 正确清理 |
| controller 重启 | 首周期不误借 idle request |
| map dump 失败 | 保持保守分配，不扩大借用 |
| map Lookup 失败 | 不用零值覆盖 `t_last/sent_bytes` |
| endpoint ID churn | 跨周期状态不串 ID |
| 多 NIC/部分探测失败 | capacity 口径和降级行为明确 |
| request 总量超过 C | 告警/拒绝行为明确 |
| 写回延迟 | 不造成长期 allocation 振荡 |

### 9.3 故障恢复

至少覆盖：agent crash/restart、节点重启、BPF map 删除/重建、qdisc 被外部修改、NIC speed 不可读或变化、BPF helper 不存在、IPsec/legacy routing 组合、新旧 agent 混合升级、配置回滚，以及关闭 request 特性后的 entry 清理。

### 9.4 性能和长期稳定性

至少测试 100/500/1000 个 endpoint、100/200/1000ms controller 周期、host 与 Pod 同时 burst、request add/update/remove、长期 allocation 振荡、FQ horizon drop、TCP 重传率、p99 延迟、controller CPU、map dump/写回频率，以及多 CPU 高并发同一 aggregate 发包。

## 10. 最终建议

### 可以保留

1. host 作为动态借用池的一等参与者；
2. host 使用 request 作为最低保证、capacity 作为上限；
3. 复用 `AllocateEffBps`、reclaim 和 idle hysteresis；
4. 用 `eff_bps` 统一控制数据面速率。

### 必须修改

1. 放弃 `aggregate == 0 && tstamp 未设置` 的 host 识别启发式；
2. 引入显式 host provenance，并验证全路径传递；
3. host pseudo endpoint 独立初始化、管理和删除；
4. map dump/Lookup 失败时采用保守 fail-safe；
5. 修复 request-only entry 清理和 endpoint ID churn；
6. 明确 request 总量超过 capacity 的行为；
7. 评估 `t_last` 并发更新对严格速率上限的影响；
8. 补齐 Helm 配置、文档和升级兼容；
9. 在提高 fraction 前完成物理链路和字节口径校准。

> **一句话结论：**“host 纳入动态借用池”是可行的架构方向；“在物理 egress 上用 zero aggregate 加 tstamp 反推 host 来源”不是可靠的数据面设计。先解决 provenance 和 fail-safe，再做 host pacing 和容量释放。
