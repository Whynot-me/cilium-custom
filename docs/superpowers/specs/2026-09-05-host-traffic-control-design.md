# Host 流量管控设计

> 设计日期：2026-09-05  
> 设计状态：待评审  
> 适用分支：`feature/20260620/edt-bandwidth-request-guarantee`

## 1. 背景与目标

当前项目使用 EDT 对 Pod 出站流量进行整形，并由节点带宽控制器根据 request、实际发送速率和 EDT backlog 动态调整 `eff_bps`。host namespace 流量在 [bpf/bpf_host.c](../../bpf/bpf_host.c) 的 `cil_from_host()` 中被设置为 aggregate 0，因此当前 host 流量不进入 EDT 控制。

现有 `node-bandwidth-fraction` 的设计意图是把节点链路容量的一部分交给 Pod，剩余部分留给 host。但目前这只是容量计算层面的静态预留，host 没有对应的数据面限速，host 突发时可能挤占 Pod request 所需容量。

本设计目标：

1. 将真正来自 host network namespace 的 IPv4/IPv6 外发流量纳入 host EDT bucket；
2. 将 host 作为动态借用池的一等参与者；
3. host 空闲时允许其 request slack 被 Pod 借用；
4. host backlog 增长时 reclaim 借出的带宽；
5. 保持 Pod request 的动态分配语义；
6. 不将 Pod、NodePort/DSR、egress gateway、L7 proxy、overlay 外层或未知流量误归为 host；
7. 采用“软上限 + request 保底”，不承诺绝对瞬时硬上限；
8. 沿用 IPsec 限制，第一阶段不支持启用 IPsec 的组合。

## 2. 流量边界和保证级别

### 2.1 纳入范围

纳入 host 管控：

- 明确从 host network namespace 发出的 IPv4/IPv6 外部出站流量；
- 经过 Cilium host routing 并最终从被管理物理设备发出的 host 流量。

不纳入 host aggregate：

- Pod 出站和 Pod 转发；
- NodePort、DSR、NAT、egress gateway 转发；
- 无法保留明确 host provenance 的 proxy 流量；
- VXLAN/Geneve overlay 外层；
- WireGuard/IPsec 外层；
- 来源未知的 zero aggregate 流量；
- ARP、ND、DHCP 等当前 EDT 不支持的协议；
- host 到本地 Pod 的流量。

不支持或无法证明来源的流量不应 fallback 为 host，而由容量安全余量覆盖。

### 2.2 保证级别

本方案采用软上限和 host request 保底：

- 正常运行时，host 长期平均速率由 `eff_bps` 控制；
- host request 需求出现时，借出带宽在控制周期内 reclaim；
- 允许 EDT 多 CPU 并发预约、控制周期和 map 采样造成短时误差；
- 不承诺任意瞬间实际速率绝对不超过 `eff_bps`。

启用 IPsec 时沿用当前行为：Bandwidth Manager 禁用，host 动态 pacing 不启用，也不承诺 host request guarantee。

## 3. 现有实现约束

### 3.1 Pod EDT 流程

普通 Pod 出站路径在 [bpf/bpf_lxc.c:1500-1555](../../bpf/bpf_lxc.c#L1500-L1555) 设置 `LXC_ID` 并调用 EDT。 [bpf/lib/edt.h:24-103](../../bpf/lib/edt.h#L24-L103) 使用 `queue_mapping` 传递 aggregate，`edt_get_aggregate()` 读取后清零，读取 `eff_bps` 后更新 `t_last`、`ctx->tstamp` 和 `sent_bytes`。

物理出口和 overlay 当前通过 timestamp guard 避免对已在 LXC/overlay 侧 pacing 的包重复整形，见 [bpf/bpf_host.c:1578-1588](../../bpf/bpf_host.c#L1578-L1588) 和 [bpf/bpf_overlay.c:845-856](../../bpf/bpf_overlay.c#L845-L856)。timestamp guard 只能防重复 pacing，不能识别来源。

### 3.2 控制器流程

控制器在 [pkg/datapath/linux/bandwidth/controller.go:91-200](../../pkg/datapath/linux/bandwidth/controller.go#L91-L200) 中计算 capacity、读取 `cilium_throttle` 观测、获取 `EdtTable` 的 request/limit、运行 `AllocateEffBps()`，再把 `eff_bps` 写回 StateDB 并由 reconciler 同步到 BPF map。

`AllocateEffBps()` 在 [pkg/datapath/linux/bandwidth/controller_alloc.go:105-264](../../pkg/datapath/linux/bandwidth/controller_alloc.go#L105-L264) 计算 lower bound、借用池、按 request 加权分配、reclaim 和 hysteresis。`request=0` 的 best-effort Pod 按 `BestEffortFloorPct` 计算 floor；未配置 limit 时，`effectiveLimit(0, capacity)` 将 limit 设为 capacity。

### 3.3 当前 host entry

当前 [pkg/datapath/linux/bandwidth/bandwidth.go:88-109](../../pkg/datapath/linux/bandwidth/bandwidth.go#L88-L109) 在 Pod bandwidth update 事件中懒创建 host entry。该 entry 的 `Bps=0、Request=0`，不能表达 host request，也不应作为新方案的生命周期基础。

host endpoint ID 默认是 `0xffff`，属于 Cilium endpoint 生命周期概念，不应与 EDT aggregate 绑定。

## 4. 总体架构

```text
host provenance marker
        |
        v
cil_from_host / host routing
        |
        v
physical egress: only explicit host provenance
        |
        v
HOST_EDT_AGGREGATE
        |
        v
cilium_throttle host entry
        ^
        |
node bandwidth controller <-> Pod Edt entries
```

组件职责：

1. **host provenance**：表示包是否明确来自 host namespace；不使用 zero aggregate 反推。
2. **`HOST_EDT_AGGREGATE`**：用于 EDT bucket 和统计，不复用 host endpoint ID。
3. **host pseudo endpoint**：放入现有 `EdtTable`/`cilium_throttle`，与 Pod 一起参与分配。
4. **共享 capacity**：host 和 Pod 使用同一个安全控制容量 `L_managed`。
5. **现有 allocation 算法**：复用 lower bound、idle lending、request-weighted allocation、reclaim 和 hysteresis。
6. **fail-safe controller**：观测、容量或写回异常时保持上一状态，不把未知状态解释为空闲。

provenance 与 aggregate 分离：

```text
provenance = 包的来源
aggregate  = 本次 EDT 调度使用的带宽 bucket
```

## 5. 数据面设计

### 5.1 provenance

优先评估现有 `MARK_MAGIC_HOST` 是否能扩展为持久 host provenance。它当前与 proxy、overlay、encrypt、SNAT 等 magic 共用字段，见 [bpf/lib/common.h:747-765](../../bpf/lib/common.h#L747-L765)，不能仅因名称包含 HOST 就假定它满足持久来源标识要求。

如果现有 mark 生命周期不足，增加独立 provenance bit 或 skb metadata。不得把 `queue_mapping` 作为跨 tail call、redirect、netns 和封装的 provenance 存储，因为 EDT 会消费它，内核也可能将其用于 TX queue hint。

### 5.2 设置和消费

在 `cil_from_host()` 中确认来源和协议后设置 host provenance，不设置 EDT aggregate：

```text
cil_from_host()
    -> 验证 IPv4/IPv6
    -> 设置 HOST provenance
    -> 不设置 aggregate
    -> 继续 host policy/routing
```

物理 egress 只对明确 host provenance 的包设置并消费 host aggregate：

```c
if (has_host_provenance(ctx) && !already_paced(ctx)) {
    edt_set_aggregate(ctx, HOST_EDT_AGGREGATE);
    ret = edt_sched_departure(ctx, proto);
}
```

这是行为约束，实际实现必须使用项目已有或新增的 provenance API。

禁止：

```text
aggregate == 0 -> host
!ctx->tstamp    -> host
来源未知       -> host
```

`edt_sched_departure()` 本身不增加“aggregate 0 自动变 host”的逻辑，以免改变所有现有调用者语义。普通 Pod 的 LXC/overlay EDT 路径保持不变。

### 5.3 provenance 生命周期

| 路径 | 处理要求 |
| --- | --- |
| host -> external | 保留 HOST provenance，物理出口进入 host EDT |
| host -> Pod | 可保留来源用于策略，但不经过物理 host EDT |
| Pod -> external | 保留 Pod provenance/aggregate，不得转成 host |
| Pod -> remote Pod | LXC/overlay 已 pacing 时避免重复 |
| NodePort/DSR/NAT | 标记为转发来源，不得 fallback 成 host |
| egress gateway | 保留真实 source provenance |
| L7 proxy | 继承原始来源或使用 proxy 专用来源 |
| health probe | 明确是否纳入其他预算，不自动纳入 host |
| VXLAN/Geneve | 外层只保留 overlay provenance |
| WireGuard/IPsec | 第一阶段不支持动态 host pacing |
| provenance 丢失 | 清除 host 资格，不默认归 host |

ARP、ND、DHCP 等当前 EDT 不支持的协议不进入 host aggregate，由 `L_wire - L_managed` 安全余量覆盖。

## 6. capacity 与百分比语义

### 6.1 容量定义

```text
L_wire    = 物理链路理论容量
L_managed = 扣除不可控流量、封装和设备开销后的安全控制容量
```

controller 共享容量使用 `L_managed`，而不是直接使用理论链路速率。`L_wire - L_managed` 用于覆盖不进入 host EDT 的协议和路径。

### 6.2 复用 `NodeBandwidthFraction`

不新增独立 `HostRequestPercent`，继续使用：

```text
--node-bandwidth-fraction = k
```

新模式语义：

```text
controller capacity = L_managed
host request       = L_managed × (1-k)
Pod 基础比例        = k
```

| `L_managed` | `k` | host request |
| ---: | ---: | ---: |
| 10 Gbit/s | 0.80 | 20% = 2 Gbit/s |
| 10 Gbit/s | 0.90 | 10% = 1 Gbit/s |
| 10 Gbit/s | 0.95 | 5% = 0.5 Gbit/s |
| 10 Gbit/s | 1.00 | 0，host 无 request 保底 |

`k=1.0` 表示 host request 为 0；如果产品要求 host 始终有最低保证，应限制最大 k 或另行规定最小 host request。

### 6.3 `NodeCapacityBytes` 语义

在 host traffic 模式下，`bandwidth-node-capacity-bytes` 统一表示 `L_managed`，即 host 和 Pod 的共享控制容量，不再表示仅 Pod 容量。

自动探测：

```text
detected link speed
    -> 安全系数/安全容量策略
    -> L_managed
    -> host request = L_managed × (1-k)
```

手工覆盖：

```text
--bandwidth-node-capacity-bytes = L_managed
host request = override × (1-k)
```

不通过 `C/k` 反推物理链路容量，避免 k 接近 0 时数值放大和运维歧义。

### 6.4 capacity 变化

推荐 capacity 下降快速生效、上升连续多个周期确认后生效；capacity 变化时先保护 request lower bound，再调整可借用池。至少暴露 `capacity_changed`、`host_request_changed` 和 `request_deficit` 指标。

## 7. host pseudo endpoint 与控制器

### 7.1 保留 ID、16-bit 传递约束与 legacy 迁移

定义独立保留值：

```text
HOST_EDT_AGGREGATE = 0xfffe
LEGACY_HOST_ID     = 0xffff
```

虽然 `EdtId.Id` 在 Go/BPF map 结构中是 `uint64`，当前 EDT aggregate 实际通过 `ctx->queue_mapping` 传递，代码注释和内核语义按低 16-bit aggregate 使用。因此 host aggregate 必须位于有效的 16-bit 非零空间；`0xfffe` 是合法且稳定的选择。

保留规则：

```text
0x0000 -> 未管理/无 aggregate
0xfffe -> 新 host pseudo entry，禁止普通 endpoint 使用
0xffff -> legacy host entry 迁移保留值，禁止新普通 endpoint 使用
```

普通 endpoint allocator、StateDB `EdtTable`、BPF map 写入和测试 fixture 都必须拒绝使用 `0xfffe`；`0xffff` 在迁移完成后也不得分配给普通 endpoint。

不使用 `node.GetEndpointID()` 作为 host aggregate。host endpoint ID 默认 `0xffff` 且运行时可能变化，host aggregate 必须稳定并与 endpoint 生命周期分离。

启用新 host traffic 模式时，manager 必须执行一次 legacy 迁移：

1. 创建或确认 `0xfffe` host pseudo entry；
2. 删除当前 `node.GetEndpointID()` 对应的旧 host entry；
3. 删除默认 legacy host ID `0xffff` 对应的旧 entry；
4. 对可识别的历史 host entry 执行同样清理，不能只依赖当前 host ID；
5. 不把旧 entry 的 `sent_bytes/t_last` 直接迁移到 `0xfffe`，新 entry 重新建立采样基线；
6. 确认 controller inputs 中只存在一个 host entry。

迁移逻辑必须能区分历史 host entry 和普通 best-effort entry，不能通过“`Bps=0、Request=0`”等不充分条件批量删除普通 Pod entry。若现有 StateDB 无法保存 entry 类型，应增加 legacy 标识或一次性迁移版本字段。

### 7.2 host entry 字段

host pseudo entry 放入现有 `EdtTable` 和 `cilium_throttle`：

```text
EndpointID      = HOST_EDT_AGGREGATE
BytesPerSecond  = L_managed
Request         = L_managed × (1-k)
EffBps          = controller 计算值
Prio            = BurstableQoSDefaultPriority（默认）
```

`Bps` 作为 controller 尚未接管或短暂失效时的静态 fallback；正常运行时由非零 `EffBps` 控制。

### 7.3 host 与 Pod 一起分配

controller 输入等价于：

```text
Host:
    ID          = HOST_EDT_AGGREGATE
    Request     = L_managed × (1-k)
    Limit       = L_managed
    Observed    = host sent_bytes 差值
    BacklogNS   = host t_last - monotonic_now
    CurrentEff  = 上周期 host eff_bps
```

host 和 Pod 一起执行现有 lower bounds、idle request lending、request-weighted target、reclaim、idle hysteresis 和 convergence。

host 空闲时 request 未使用部分可以借出；host backlog 超阈值时 host 成为 wanter，借出部分被 reclaim。

### 7.4 priority 语义

当前 `Prio` 不参与 `AllocateEffBps()` 的 request 权重，但会在 [bpf/lib/edt.h:99-103](../../bpf/lib/edt.h#L99-L103) 转换为 skb priority 并影响 FQ/qdisc 服务顺序。若 host 默认使用 Guaranteed priority，host burst 可能在 qdisc 层先于 Pod request 出队，与 controller 层的 request 公平性产生张力。

因此第一阶段 host 默认使用 `BurstableQoSDefaultPriority`，host 的 request 保证由 lower bound、borrow/reclaim 和 `eff_bps` 实现，而不是由最高 qdisc priority 实现。若后续确需降低关键控制面延迟，再提供显式 host priority 配置，并单独验收其对 Pod request 延迟的影响。priority 只能表达服务顺序偏好，不能替代 request 保证，也不能默默提高 controller 分配权重。

注意 `Prio` 值与 FQ band 的关系不是"数值越大 band 越高"：当前常量为 `Guaranteed=6+1`、`Burstable=8+1`、`BestEffort=5+1`（[bpf/lib/edt.h:99-103](../../bpf/lib/edt.h#L99-L103) 会减 1 后写入 `ctx->priority`），实际落入的 band 由 FQ priomap 决定。因此不能仅凭常量名断定 host 落在"中等 band"，阶段 1 必须用 pwru/tc 实测确认 host 包实际进入的 FQ band，并验证 host burst 不会在 qdisc 层抢先于 Pod request 出队——否则 §7.4 想规避的"host 抢先服务"风险并未真正消除。

### 7.5 entry 生命周期

```text
Bandwidth Manager Start
    -> 检查 host traffic 开关和非 IPsec 条件
    -> 创建/更新 HOST_EDT_AGGREGATE entry
    -> 设置 Bps=L_managed、Request=L_managed×(1-k)、EffBps=0、Prio=Burstable
    -> 等待 reconciler 同步到 BPF map

Controller first cycle
    -> 读取 host sent_bytes/t_last
    -> 建立采样基线
    -> 不根据首个样本借出 host request

Controller subsequent cycles
    -> 计算 host observed/backlog
    -> 与 Pod 一起运行 allocation
    -> 写回 host eff_bps

Manager Stop 或功能关闭
    -> 停止 host 动态更新
    -> 清理 host pseudo entry 和 host controller 状态
```

host entry 不由普通 Pod 的 `UpdateBandwidthLimit()` 或 `DeleteBandwidthLimit()` 删除，普通 endpoint churn 不得影响 host entry。

### 7.6 effective lower bound 与 overcommit

不能只将 host request 和 Pod request 相加判断容量，因为当前算法还把 best-effort floor 纳入 `lower`，并且会按 endpoint limit 对 lower 进行 clamp。controller 应使用与 `AllocateEffBps()` 一致的 effective lower bound：

```text
hostLower = min(hostRequest, hostLimit)
requestPodLower[i] = min(PodRequest[i], PodLimit[i])
bestEffortLower[i] = min(floorShare, PodLimit[i])
    # 仅对 Request[i] == 0 的 best-effort Pod

effectiveLower = hostLower + sum(requestPodLower) + sum(bestEffortLower)
```

其中 `floorShare` 按当前 `BestEffortFloorPct`、capacity 和 best-effort 数量计算，整数除法、Pod limit clamp 和 endpoint churn 都必须使用实际算法结果，而不是单独维护第二套预算账本。

当 `effectiveLower <= L_managed` 时允许正常计算 borrow pool。当 `effectiveLower > L_managed` 时进入 `lower_bound_overcommit`：

- 记录 `request_overcommit` 和 `lower_bound_overcommit`；
- 记录 host、request Pod、best-effort 各自 deficit；
- 停止新增 idle lending；
- 不对外宣称全部 request/floor 都有保证；
- 按 `AllocateEffBps()` 的实际 clamp 结果执行，等待 request、Pod 数量或 capacity 变化。

### 7.7 不变量

在容量和观测正常、没有 lower-bound overcommit 时：

```text
0 < host eff_bps <= host limit <= L_managed
host request = L_managed × (1-k)
effective lower bound of all entries <= L_managed
host entry 不得因普通 endpoint ID churn 被覆盖、删除或复用
controller 更新不得清零 host 的 t_last 和 sent_bytes
```

`best-effort floor` 是算法 lower bound 的一部分，不应再与 host reserve、Pod pool 维护成互相独立且可能分叉的硬预留账本。

## 8. 生命周期、故障降级与一致性

### 8.1 采样基线

`prevBytes` 只存在 controller 进程内存。host entry 首次创建、BPF map 重建或 controller 重启后必须重新建立基线：

1. 第一个周期只保存 `sent_bytes`/`t_last`；
2. 第二个周期开始计算 observed；
3. 基线未完成前禁止借出无法确认的 idle request。

### 8.2 map dump 失败

全量或部分观测失败时，保留上一周期 `eff_bps`，禁止新增 idle lending，不把缺失样本视为 `observed=0`，并记录指标和限频日志。

### 8.3 map 写回失败与 config/stats 分离

覆盖风险只在 controller 写回 `eff_bps` 时出现。阶段 1（静态 `Bps`，controller 不写回 `eff_bps`）没有这一覆盖窗口，因此 map split 是**进入阶段 2 动态借用的硬门槛**，而非阶段 1 的前置条件。动态 host pacing 上线前，必须将控制面配置和数据面统计拆成两个 BPF map，不能继续依赖整条 value 的 RMW：

```text
cilium_throttle_config
    -> bps / eff_bps / request / prio / t_horizon_drop

cilium_throttle_stats
    -> t_last / sent_bytes
```

数据面读取 config，并只更新 stats；controller 只更新 config，并只读取 stats。这样 controller 写回 host `eff_bps` 不会覆盖 host 高频发送期间的 `sent_bytes/t_last` 累加。

现有 combined map 需要提供迁移路径：先创建新 config/stats map，初始化 config 和 stats，再切换 BPF 程序和 controller，确认新路径稳定后清理旧 map。旧 map 中的 stats 不应与新 host entry 直接拼接；切换后按 entry 建立采样基线。

在 map split 完成前：

- host dynamic pacing 不得进入阶段 2；
- `throttleOps` 的 Lookup 非“entry 不存在”错误时直接失败重试；
- 不使用零值 `t_last/sent_bytes` 覆盖数据面字段；
- 任何保留 RMW 的兼容路径必须明确标为非 host 生产路径。

map split 解决的是 controller 覆盖数据面 stats 的问题，不解决 `t_last` 多 CPU 读后写预约的并发问题；后者仍属于本设计接受的软上限限制。

### 8.4 capacity 探测失败

首次启动探测失败时不启用 host 动态 pacing，使用明确的静态 fallback 或保持功能关闭并记录告警。运行中探测失败时保留上一次有效 `L_managed` 和 host request，暂停容量变化和新增借用，保留已写入 `eff_bps`；连续失败时进入保守模式等待恢复。

### 8.5 EDT 并发限制

[bpf/lib/edt.h:73-91](../../bpf/lib/edt.h#L73-L91) 对 `t_last` 使用读后写，不是 compare-and-swap 原子预约。同一 aggregate 多 CPU 并发发包时可能出现短时 reservation 覆盖和实际速率超出 `eff_bps`。本设计将其作为软上限的已知限制；如需更强上限，应另行研究 per-CPU reservation、原子更新或 qdisc 串行化。

### 8.6 关闭、回滚和升级

关闭 host traffic 时，先停止 controller host 更新和新增借用，再删除 `HOST_EDT_AGGREGATE` entry，最后清理 host controller 状态。关闭后包可以恢复放行，但不得留下 stale host entry。回滚到不认识 pseudo endpoint 的旧版本前，必须先清理保留 entry。

### 8.7 request-only entry 删除路径

对应评审 5.3。当前 [pkg/endpoint/bpf.go:887-890](../../pkg/endpoint/bpf.go#L887-L890) 的删除条件与 `bps` 相关，`bps=0、request>0` 的 request-only endpoint 删除时可能不清理对应的 `EdtTable`/BPF entry，从而留下 stale entry，继续参与 managed 统计、request pool 和 best-effort floor。

设计要求：

- endpoint 删除必须基于“该 endpoint 是否存在 bandwidth entry”，而不是 `bps != 0`；
- request-only entry 删除后必须同时清理 `EdtTable`、`cilium_throttle` 和 controller 的跨周期状态；
- host pseudo entry 不走此路径，由第 7.5 节的独立生命周期管理；
- 增加针对 `bps=0、request>0` 的删除单元测试。

### 8.8 跨周期状态清理与 ID churn

对应评审 5.4。[controller_cycle.go:76-93](../../pkg/datapath/linux/bandwidth/controller_cycle.go#L76-L93) 主要在 `len(prevBytes) > len(inputs)` 时清理旧状态，若“删除一个 endpoint、同时新增一个 endpoint”导致数量不变，旧 ID 的 `prevBytes` 和 `lastLentIdle` 可能残留，造成新 endpoint 复用旧 ID 时读到错误历史。

设计要求：

- 每周期以当前存活 endpoint 集合为准清理跨周期状态，而不是只比较数量；
- 确认 `forget()`（[controller_cycle.go:97-101](../../pkg/datapath/linux/bandwidth/controller_cycle.go#L97-L101)）在生产 endpoint 删除路径上被可靠调用，或改为每周期集合式清理；
- host pseudo entry 的 ID 为保留值，不参与 endpoint ID 复用，但其跨周期状态也必须在功能关闭时清理；
- 增加“删除+新增同 ID”与“删除+新增等量不同 ID”的 churn 单元测试。

## 9. 配置接口

建议配置：

```text
--enable-bandwidth-manager
--enable-bandwidth-request
--enable-bandwidth-host-traffic
--node-bandwidth-fraction
--bandwidth-node-capacity-bytes
```

语义：

```text
--enable-bandwidth-host-traffic
    独立控制 host 动态管控。
--node-bandwidth-fraction = k
    host request = L_managed × (1-k)。
--bandwidth-node-capacity-bytes
    host traffic 模式下表示共享控制容量 L_managed。
```

校验：

- `k` 校验为 `(0,1]`；
- `k=1` 明确表示 host request 为 0；
- `NodeCapacityBytes=0` 表示自动探测；
- host traffic 关闭时不创建 pseudo entry；
- IPsec 启用时自动禁用并告警；
- request 总量超容量时进入可观测 overcommit，不静默伪造 guarantee。

必须同步补齐 Helm values、schema、ConfigMap template、agent 命令行文档和升级/回滚说明。

### 9.1 backlog 阈值和遗留配置

对应评审 6.3。当前需求判定只使用 `BacklogNS`（[controller_alloc.go:80-85](../../pkg/datapath/linux/bandwidth/controller_alloc.go#L80-L85)），`SaturatedPct` 已不参与判定但仍保留在配置结构体和 flag 中，`BacklogThresholdNS` 的注释与默认值也不一致（默认 1ms，注释描述为更大值）。

第一阶段决策：

- 保留 `SaturatedPct` 配置和解析以兼容已有启动参数，但标记 deprecated，并明确它不再影响当前分配算法；后续主版本再考虑移除；
- 统一 `BacklogThresholdNS` 的代码默认值、flag help、架构文档和验证文档；
- host 第一阶段复用统一的 `BacklogThresholdNS`，不新增 host 专用阈值，避免两套需求信号语义分叉；
- 只有现场证明 host 控制面/日志/镜像拉取等 workload 需要不同阈值时，才新增 host-specific flag，并要求独立校准和测试。

### 9.2 与验证文档对齐

对应评审第 7 节。已有 [docs/qos-request-verification-guide.md](../../docs/qos-request-verification-guide.md) 必须与本设计同步更新：

- 明确 `managed_*` 指标是否包含 host pseudo entry，以及三类指标（`managed_pods`、`managed_host_entries`、`managed_endpoints`）的口径；
- 文档中预期的 cycle 日志必须与实际 controller 输出一致，否则同步修正代码或文档；
- 文档中的 ConfigMap/Helm 示例必须确保 Helm 能真正渲染 host traffic 相关参数；
- 增补 host provenance 观测、host request/eff_bps 和字节口径核对的验证步骤。

## 10. 可观测性

至少增加：

```text
host_entry_present
host_request_bytes_per_second
host_limit_bytes_per_second
host_eff_bps
host_observed_bytes_per_second
host_backlog_ns
host_idle_lent_bytes_per_second
host_request_deficit
host_request_overcommit
host_reclaim_count
host_observation_failures
host_eff_bps_write_failures
host_capacity_probe_failures
host_provenance_packets
host_provenance_bytes
host_unknown_provenance_bytes
```

现有 endpoint 指标应区分：

```text
managed_pods
managed_host_entries
managed_endpoints
```

观测模式还应区分 explicit host provenance、explicit Pod aggregate、aggregate-zero、already-paced、NodePort/proxy/health 和 unknown provenance 字节。

## 11. 测试与验收

### 11.1 BPF 单元测试

必须验证：

- host provenance 设置后物理 egress 能识别；
- 非 host provenance 不会 fallback 成 host；
- `edt_get_aggregate()` 不影响独立 provenance；
- host aggregate 使用 `HOST_EDT_AGGREGATE`；
- 已有有效未来 `tstamp` 不重复 pacing；
- host `tstamp=0` 时仍按 provenance 正确处理；
- ARP/ND 不进入 host EDT；
- zero aggregate 的 Pod、NodePort、proxy、未知流量均不会进入 host bucket。

### 11.2 控制器单元测试

至少覆盖：

- `k=0.9` 时 host request 为 `capacity×0.1`；
- host limit 为 capacity；
- best-effort Pod 的 floor 和未配置 limit 语义保持正确；
- host 空闲时 request slack 可借；
- host backlog 超阈值时触发 reclaim；
- host `eff_bps` 为正且不超过 limit；
- host 不计入 managed pod 数；
- host entry 不受 Pod entry 删除影响；
- legacy host entry（当前 host ID、0xffff）迁移后不再参与 controller；
- `0xfffe/0xffff` 保留值不能被普通 endpoint 使用；
- `k=1.0` 的 host request 为 0；
- effective lower bound、best-effort floor clamp 和 overcommit；
- capacity 变化和 overcommit；
- 首周期基线；
- dump/Lookup/writeback 失败；
- config/stats map 分离后 host `sent_bytes/t_last` 不被 eff_bps 更新覆盖；
- sent_bytes 回退和 entry 重建；
- endpoint ID churn。

### 11.3 集成流量测试

必须覆盖：

```text
host -> external
host -> Pod
Pod -> external
Pod -> remote Pod
Pod -> NodePort/DSR
external -> NodePort -> remote backend
egress gateway
L7 proxy
health probe
VXLAN/Geneve
native routing
```

每个场景验证来源分类、`sent_bytes` 归属、是否重复 pacing、实际 host/Pod 速率和物理 NIC 字节口径。

### 11.4 故障注入

至少注入删除和重建 `cilium_throttle` entry/map、map dump/Lookup 失败、`eff_bps` 写回失败、controller/agent/节点重启、设备 speed 不可读或变化、qdisc 外部修改、删除/重复创建 host pseudo entry、配置关闭和版本回滚。

验收行为：故障不把流量解释为空闲，不产生新的错误 lending，不用零值覆盖数据面统计，恢复后自动重新建立基线。

### 11.5 性能和稳定性

至少测试 100、500、1000 个 endpoint，100ms、200ms、1000ms controller period，host 与 Pod 同时 burst，多 CPU 同一 aggregate 并发发包，持续运行 1 小时以上，以及 FQ horizon drop、TCP retransmission、p99/p999 latency、controller CPU、map dump latency 和 StateDB/reconciler 写入频率。

### 11.6 灰度阶段

#### 阶段 0：只观测与 provenance 放行门槛

不设置 host aggregate，不改变 host 发包行为，只记录显式 provenance 和候选流量组成，确认 host、Pod、转发、proxy、health 和未知流量边界。

阶段 0 是进入任何 host pacing 的硬门槛，必须同时满足：

1. `cil_from_host -> host routing -> physical egress` 全路径中 HOST provenance 持续存在，不被 `bpf_clear_meta`、tail call、redirect 或 EDT aggregate 消费清除；
2. Pod、NodePort/DSR/NAT、egress gateway、proxy、overlay 外层和未知流量不会被误打 HOST provenance；
3. zero aggregate 和 `tstamp==0` 不再参与 host 推断；
4. explicit host provenance bytes 能与 host 实际流量、物理 NIC 计数对账；
5. unknown provenance bytes 可观测且没有未解释的大比例；
6. IPsec 仍明确禁用 host dynamic pacing。

任一门槛未满足，只能继续观测，禁止进入阶段 1。

#### 阶段 1：静态 host pacing

启用显式 host provenance 和 host entry，使用静态 `Bps`，暂不动态借用。确认 host 上限链路、没有 Pod 误限速和没有重复 pacing。

#### 阶段 2：动态 host request

启用 host pseudo endpoint，使用 `host request = L_managed × (1-k)`，先在测试节点和小规模节点启用，推荐初始 `k=0.90`，使用保守 `L_managed`。

#### 阶段 3：扩大范围

仅在 host provenance 误分类为零或已解释、host request deficit 无异常、host backlog 在目标 reclaim 周期内恢复、Pod request 无回归且延迟/重传/FQ drop/controller CPU 无不可接受变化后扩大范围。第一轮不直接使用 `k=1.0`，也不全节点开启。

## 12. 主要风险与缓解措施

| 风险 | 影响 | 缓解 |
| --- | --- | --- |
| provenance 丢失或误标记 | Pod/转发流量被当作 host | 显式来源标记、观测阶段和负例测试 |
| `queue_mapping` 被消费或与 TX hint 冲突 | 来源判断错误、队列行为异常 | provenance 与 aggregate 分离 |
| map dump 失败被当成 observed=0 | 错误借出 request | 失败周期保留旧 allocation、禁止 lending |
| controller 重启首周期无基线 | 暂时误判 idle | 首周期只建基线 |
| RMW 并发覆盖 | 统计误差、反馈偏差 | host pacing 前拆分 config/stats map |
| `t_last` 非原子预约 | 短时超软上限 | 明确软上限，不承诺硬实时 |
| effective lower bound 超 capacity | 无法同时满足 request/floor | lower-bound overcommit 指标、告警和 deficit |
| host Guaranteed priority | qdisc 先服务 host，Pod 延迟受影响 | 默认 Burstable，priority 与 request 分离 |
| capacity 探测偏高 | 物理出口排队/丢包 | `L_managed` 安全余量、实测校准 |
| 多 NIC 口径错误 | capacity 计算失真 | 第一阶段限制多出口并验证共同瓶颈 |
| stale host entry | 旧版本误处理或资源泄漏 | 独立生命周期、关闭/回滚清理 |
| IPsec/加密路径重复计费 | 速率错误 | 沿用 IPsec 禁用限制 |

## 13. 最终设计结论

本设计采用：

```text
显式 host provenance
    + 独立 HOST_EDT_AGGREGATE
    + host pseudo endpoint
    + NodeBandwidthFraction 补集作为 host request
    + L_managed 共享容量
    + 现有 EDT request/borrow/reclaim 算法
    + fail-safe controller
    + 分阶段灰度
```

最终行为：

```text
host 空闲     -> host request slack 可被 Pod 借用
host 突发     -> host backlog 触发 reclaim
Pod request   -> 与 host 一起参与共享容量分配
来源未知     -> 不进入 host bucket
IPsec        -> 沿用现有限制，不启用 host 动态管控
```

明确禁止：

```text
aggregate == 0 -> host
!tstamp        -> host
provenance 不明 -> host
```

> host 纳入动态借用池是可落地的方向；可靠实现必须在来源明确的位置设置 provenance，在物理 egress 只对明确 host 流量使用 host EDT bucket，并以 `NodeBandwidthFraction` 的补集计算 host request。任何无法证明来源的流量都不能通过 zero aggregate fallback 归入 host。
