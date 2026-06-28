---
title: EDT 带宽 Request 保证 — 控制面/数据面架构与核心算法
date: 2026-06-21
status: draft
comet_change: wire-egress-request-annotation
role: technical-design
canonical_spec: openspec
archived-with: 2026-06-25-wire-egress-request-annotation
status: final
---

# EDT 带宽 Request 保证 — 架构与算法

## 总体架构

```
                          ┌──────────────────────────────────────┐
                          │            K8s API Server            │
                          │  pod annotations:                    │
                          │   kubernetes.io/egress-bandwidth     │
                          │   bandwidth.cilium.io/egress-request │
                          └──────────────┬───────────────────────┘
                                         │ watch
                                         ▼
┌──────────────────────────────────────────────────────────────────────────────────────┐
│                              控制面 (Go)                                              │
│                                                                                      │
│  pkg/k8s/watchers/pod.go                                                             │
│    annoChangedBandwidth ─── 检测注解变更                                              │
│         │                                                                           │
│         ▼                                                                           │
│  pkg/endpoint/policy.go                                                             │
│    UpdateBandwidthPolicy(bwm, egress, request, prio)                                │
│         │                                                                           │
│         ▼                                                                           │
│  pkg/endpoint/events.go                                                             │
│    EndpointPolicyBandwidthEvent.Handle()                                            │
│      → GetBytesPerSec() 解析 request 注解 (bytes/sec)                                │
│      → UpdateBandwidthLimit(epID, bps, requestBps, prio)                            │
│         │                                                                           │
│         ▼                                                                           │
│  pkg/datapath/linux/bandwidth/bandwidth.go                                          │
│    manager.UpdateBandwidthLimit()                                                   │
│      → NewEdt(epID, bps, request, prio) 插入 statedb Table[Edt]                     │
│         │                                                                           │
│    ┌────┴──────────────────────────────┐                                            │
│    │  Table[Edt] (statedb RWTable)     │                                            │
│    │  Fields: EndpointID               │                                            │
│    │          BytesPerSecond (limit)   │                                            │
│    │          Request                  │  <── 控制面的"配置"层                       │
│    │          EffBps                   │  <── 控制面的"算法输出"层                    │
│    │          Prio / TimeHorizonDrop   │                                            │
│    │          Status (reconciler)      │                                            │
│    │          tLast / sentBytes        │  (包内传递, 不存 statedb)                   │
│    └────┬──────────────────────────────┘                                            │
│         │                                                                           │
│    ┌────┴──────────────────────────────┐                                            │
│    │  reconciler (statedb → BPF map)   │                                            │
│    │  ops: throttleOps                 │                                            │
│    │    → read-modify-write 保护数据面字段                                           │
│    │    → 保留 tLast, sentBytes 不覆盖                                               │
│    └────┬──────────────────────────────┘                                            │
│         │                                                                           │
│    ┌────┴──────────────────────────────┐                                            │
│    │  bandwidthController (周期循环)   │                                            │
│    │  每个周期:                        │                                            │
│    │    Step 1: 探测 C (sysfs link speed × fraction)                                │
│    │    Step 2: Dump BPF map 读数      │                                            │
│    │    Step 3: 读 Edt Table 配参数     │                                            │
│    │    Step 4: sampleRate → 算速率     │                                            │
│    │    Step 5: AllocateEffBps → 算法   │                                            │
│    │    Step 6: 写回 EffBps → Edt Table │                                            │
│    └────────────────────────────────────┘                                            │
│                                                                                      │
│  交互的唯一媒介: cilium_throttle BPF map (Hash, key=edt_id, value=edt_info, 56B)     │
└──────────────────────────────────────────────────────────────────────────────────────┘
                                        │
                 BPF Map ───────────────┤
                                        │
                                        ▼
┌──────────────────────────────────────────────────────────────────────────────────────┐
│                              数据面 (BPF C)                                          │
│                                                                                      │
│  bpf/lib/edt.h: edt_sched_departure(ctx, proto)                                     │
│                                                                                      │
│  ┌─ 1. edt_get_aggregate(ctx) → aggregate id (16 bit, 取自 queue_mapping)            │
│  ├─ 2. map_lookup_elem(THROTTLE_MAP, &aggregate) → info (edt_info *)                 │
│  ├─ 3. rate = info->eff_bps ? : info->bps                                            │
│  │        ├─ eff_bps > 0 → 使用控制器的动态天花板                                     │
│  │        └─ eff_bps == 0 → 回退静态 limit (兼容未托管 entry)                         │
│  ├─ 4. if (!rate) goto out           ← rate=0 → 不限速, 直接放行                     │
│  ├─ 5. EDT 整形:                                                                     │
│  │      now = ktime_get_ns()         ← CLOCK_MONOTONIC                               │
│  │      delay = len × NSEC_PER_SEC / rate                                            │
│  │      t_next = t_last + delay                                                      │
│  │      if t_next ≤ now → 不整形, t_last=now                                          │
│  │      elif t_next - now > horizon → CTX_ACT_DROP (丢包)                            │
│  │      else → ctx->tstamp = t_next, t_last = t_next                                 │
│  └─ 6. out: 累加计数 + 设 prio                                                       │
│         __sync_fetch_and_add(&info->sent_bytes, ctx_wire_len(ctx))                   │
│         if info->prio → ctx->priority = info->prio - 1                               │
│         return CTX_ACT_OK                                                            │
│                                                                                      │
└──────────────────────────────────────────────────────────────────────────────────────┘
```

## 数据面：EDT 整形与计数器维护

### 2.1 edt_sched_departure 算法

每包在 egress 路径上调用，决定是否放行以及是否整形。

```
输入: ctx (skb), proto (L3 协议)
输出: CTX_ACT_OK (放行) 或 CTX_ACT_DROP (丢弃)

算法:
  1. 从 ctx->queue_mapping 取出之前存入的 aggregate id (16 bit)
  2. 查 THROTTLE_MAP → edt_info

  3. 确定整形速率:
     rate = info->eff_bps           // 控制面写回的动态天花板
          ?: info->bps              // eff_bps=0 → 回退静态 limit

  4. rate == 0 → 不限速, 直接跳 out

  5. 算出 departure time:
     now = ktime_get_ns()           // CLOCK_MONOTONIC, 与控制面同源
     delay = wire_len × NSEC_PER_SEC / rate
     t_next = info->t_last + delay

     if t_next ≤ now:
       // 包无需等待, 更新 t_last 并放行
       info->t_last = now
     else:
       // 包需要被推到未来
       if t_next - now > info->t_horizon_drop:
         return CTX_ACT_DROP        // 超过 drop horizon, 丢包
       info->t_last = t_next
       ctx->tstamp = t_next         // 通知 FQ qdisc 延迟发送

  6. out:
     sent_bytes += wire_len         // 原子累加
     if prio != 0: ctx->priority = prio - 1
     return CTX_ACT_OK
```

### 2.2 edt_info 结构（map value, 56B）

| 偏移 | 字段 | 大小 | 所属 | 说明 |
|------|------|------|------|------|
| 0 | bps | u64 | 控制面 | 静态 limit |
| 8 | t_last | u64 | **数据面** | EDT 上次 departure 时间戳 |
| 16 | t_horizon_drop | u64 | 控制面 | drop horizon |
| 24 | prio | u32 | 控制面 | 优先级 |
| 28 | pad_32 | u32 | — | 保留对齐 |
| 32 | **eff_bps** | u64 | 控制面写 | 有效天花板（动态），0=未托管 |
| 40 | **request** | u64 | 控制面写 | 最小保证速率 |
| 48 | **sent_bytes** | u64 | **数据面写** | 累计发送字节计数器 |

`t_last` 和 `sent_bytes` 由数据面独占读写，控制面通过 `throttleOps` 的 read-modify-write 保证永远不覆盖这两个字段。

## 控制面：配置传递链

### 3.1 注解 → statedb

```
K8s pod annotations:
  kubernetes.io/egress-bandwidth      → BytesPerSecond (limit)
  bandwidth.cilium.io/egress-request  → Request (最小保证)

传递链:
  pod.go (k8s watcher)
    → 检测 annoChangedBandwidth (含 request 注解)
    → Endpoint.UpdateBandwidthPolicy(bwm, egress, request, prio)
       (pkg/endpoint/policy.go)
    → 构造 EndpointPolicyBandwidthEvent (pkg/endpoint/events.go)
       → 新增 bandwidthRequest 字段
    → handler:
       → requestBps = GetBytesPerSec(annotation)       // resource.ParseQuantity
       → UpdateBandwidthLimit(epID, bps, requestBps, prio)
          (pkg/datapath/linux/bandwidth/bandwidth.go)
       → manager.UpdateBandwidthLimit:
          → NewEdt(epID, bps, request, prio)            // 构造 Edt
          → EdtTable.Insert(txn, edt)                   // 插入 statedb
```

### 3.2 statedb → BPF map (reconciler)

```
stateDb Table[Edt] (RWTable)
  │
  ├─ BinaryKey()   → EdtId{id}       (key 序列化)
  ├─ BinaryValue() → edtInfoFromEdt() (value 序列化)
  │
  └─ reconciler 检测 Status=Pending 的 entry
       │
       ▼
     throttleOps.Update()
       ├─ Lookup BPF map 当前值
       ├─ 读取 info->tLast, info->sentBytes (数据面字段)
       ├─ entry = entry.withDatapathFields(tLast, sentBytes)
       └─ 写入 BPF map (保留数据面字段, 只覆盖控制面字段)
```

这是**控制面写回的唯一路径**。控制器只管更新 `Table[Edt].EffBps`，reconciler 异步负责落地到 BPF map。

## 控制面：周期控制器

### 4.1 reconcileCycle 完整流程

启动条件：`EnableBandwidthManager && EnableBandwidthRequest`

```
周期 (默认为 BandwidthControlPeriodMS = 200ms):
  ┌─────────────────────────────────────────────────────────┐
  │ reconcileCycle(ctx)                                     │
  │                                                         │
  │ Step 1. 探测 C                                          │
  │   devs = selectedDeviceNames()                          │
  │     从 Devices table 取 Selected=true 的设备名           │
  │   capacity = computeNodeCapacity(devs, fraction, read)  │
  │     for each dev:                                       │
  │       mbps = read(/sys/class/net/<dev>/speed)           │
  │       totalMbps += mbps (多设备求和)                     │
  │     C = totalMbps × 1_000_000 / 8 × fraction            │
  │        (Mbps → bytes/sec × 系数 k∈(0,1], 默认0.9)       │
  │   失败 → 跳过本周期, 保持纯 limit, 告警日志               │
  │                                                         │
  │ Step 2. 从 BPF map 读观测值                              │
  │   ThrottleMap().DumpWithCallback(func(k, v) {          │
  │     observed[epID] = {                                  │
  │       sentBytes: info->SentBytes,                       │
  │       tLast:     info->TimeLast - now (backlog),        │
  │       effBps:    info->EffBps                           │
  │     }                                                   │
  │   })                                                    │
  │   now = monotonicNowNS() (CLOCK_MONOTONIC)              │
  │                                                         │
  │ Step 3. 读 Edt Table, 组装输入                           │
  │   for each e in EdtTable.All(txn):                      │
  │     limit = effectiveLimit(e.BytesPerSecond, capacity)  │
  │     // limit==0 → C (未配限速视为节点容量)               │
  │     input[i] = cycleInput{                              │
  │       epID, request, limit,                             │
  │       sentBytes: o.sentBytes,                           │
  │       backlogNS: o.tLast,                               │
  │       currentEff: o.effBps                              │
  │     }                                                   │
  │                                                         │
  │ Step 4. 构造 AllocParams + 跑算法                       │
  │   allocParams = {                                       │
  │     Capacity: capacity,                                 │
  │     BestEffortPct, Alpha, AlphaUp,                      │
  │     ReclaimCycles, SaturatedPct, BacklogThreshN,        │
  │     IdleHysteresisBytes: capacity × IdleHysteresisPct / 100,│
  │     LentIdle: c.rc.lastLentIdle,   // 跨周期 per-lender 迟滞│
  │   }                                                    │
  │   runCycle 内构造 PodState 时设置 ID: epID              │
  │   effs = runCycle(inputs, allocParams, periodMS)        │
  │     → 见第 5 节                                          │
  │                                                         │
  │ Step 5. 写回 Edt Table                                  │
  │   for epID, eff in effs:                                │
  │     obj, found = EdtTable.Get(wtxn, epID)               │
  │     if !found: continue                                 │
  │     if obj.EffBps == eff: continue (skip)               │
  │     obj.EffBps = eff                                    │
  │     obj.Status = reconciler.StatusPending()              │
  │     EdtTable.Insert(wtxn, obj)                           │
  └─────────────────────────────────────────────────────────┘
```

### 4.2 日志退避策略 (probeLogDecision)

C 探测连续失败时使用状态机控制日志频率，避免刷屏：

```
probeOK 初始 = true (视为"上次成功")

周期判定:
  失败 && prevOK=true  → 首次失败 → Warn + 记录
  失败 && prevOK=false → 连续失败 → 不记录 (metric 持续计数)
  成功 && prevOK=false → 恢复 → Info
```

## 核心分配算法

### 5.1 输入定义

**每 pod 输入** (`PodState`, [controller_alloc.go:14](/pkg/datapath/linux/bandwidth/controller_alloc.go#L14)):

| 字段 | 类型 | 来源 | 说明 |
|------|------|------|------|
| `Request` | u64 | 注解 | 最小保证 (0=best-effort) |
| `Limit` | u64 | 注解→`effectiveLimit` | 速率天花板 (未配=C) |
| `Observed` | u64 | `sampleRate` | 本周期的实际发送速率 |
| `BacklogNS` | u64 | 数据面 `t_last - now` | EDT 积压 (需求信号) |
| `CurrentEff` | u64 | 上一周期写入的 EffBps | 收敛起点, 0=新 pod |
| `RateUnavailable` | bool | `sampleRate` | 本周期速率不可信 |
| `ID` | u16 | `runCycle`(epID) | lastLentIdle 查找键, PodState 标识 |

**全局参数** (`AllocParams`, [controller_alloc.go:37](/pkg/datapath/linux/bandwidth/controller_alloc.go#L37)):

| 字段 | 默认 | 说明 |
|------|------|------|
| `Capacity` (C) | sysfs×k | 节点可分配带宽 (bytes/sec) |
| `BestEffortPct` | 5 | best-effort 地板百分比 |
| `Alpha` | 50 | 慢步长 EMA (争用/再平衡) |
| `AlphaUp` | 100 | 快步长 EMA (冷启动) |
| `ReclaimCycles` | 2 | 保 request 收回的周期上界 |
| `SaturatedPct` (β) | 90 | 饱和率阈值 (辅助需求信号) |
| `BacklogThreshN` | 1,000,000 (1ms) | 需求判定主信号阈值 (ns) |
| `IdleHysteresisBytes` | 0 (off) | 迟滞阈值 (bytes/sec), C×pct/100; 0=关闭迟滞 |
| `LentIdle` | nil (off) | 跨周期 lastLentIdle 引用; nil=关闭迟滞 |

### 5.2 sampleRate — 速率采样 ([controller_sample.go](/pkg/datapath/linux/bandwidth/controller_sample.go))

```
sampleRate(prev, cur uint64, periodMS int) → (rate uint64, ok bool)

if cur < prev:      // 计数器重置 / entry 重建
    return 0, false // 本周期速率不可用
if periodMS ≤ 0:
    return 0, false
delta = cur - prev
rate = delta × 1000 / periodMS    // bytes/sec
return rate, true
```

### 5.3 wantsMore — 需求判定 ([controller_alloc.go:64](/pkg/datapath/linux/bandwidth/controller_alloc.go#L64))

```
需求判定 = 主信号 OR 辅信号

主信号 (EDT 积压):
  BacklogNS > BacklogThreshN
  → 数据面正在被当前 eff_bps 限速 (t_last 被推到 now + delay)

辅信号 (饱和率):
  CurrentEff > 0 && Observed ≥ CurrentEff × SaturatedPct / 100
  → pod 已经用到了当前天花板，正在压上限

仅"想要更多"的 pod 参与借用池瓜分；满足型不分。
```

### 5.4 AllocateEffBps — 完整算法 ([controller_alloc.go:93](/pkg/datapath/linux/bandwidth/controller_alloc.go#L93))

```
输入: pods []PodState, pr AllocParams
输出: effs []uint64   (index-aligned, 每个值严格正)

──── Step 1: 下界 lower[i] ────

floorTotal = C × BestEffortPct / 100        // 全局 best-effort 地板
floorShare = floorTotal / beCount
floorShare = max(floorShare, 1)              // 至少 1 byte/sec

lower[i] = request[i]  if request[i] > 0    // request pod
         = floorShare  if request[i] == 0   // best-effort pod
lower[i] = min(lower[i], limit[i])           // 不超自身 limit

──── 数学含义 ────
下界:
  r_i          if request_i > 0
  ⌊C × p / 100 / be_count⌋   if request_i = 0

保证: Σlower ≤ C  (除非超订, 由外部准入保证)
保证: lower_i ≥ 1, 所以 eff_bps 永不=0 (数据面不变量)

──── Step 2: 借用池 ────

// 全局余量
reserved = Σ lower_i
pool = C - reserved

// 加闲置 request — per-lender 迟滞
// 每个 lender pod 独立维护 lastLentIdle:
//   |candidate - last| < IdleHysteresisBytes → 保持上周期值
//   |candidate - last| ≥ IdleHysteresisBytes → 更新
for each pod:
  if request_i == 0 OR RateUnavailable OR Observed_i ≥ request_i:
    continue
  candidate = request_i - Observed_i
  if IdleHysteresisBytes == 0 OR LentIdle == nil:
    pool += candidate
    continue
  last = LentIdle[id_i]
  if last not exists:             // 首周期直接初始化
    pool += candidate
    LentIdle[id_i] = candidate
  else:
    diff = |candidate - last|
    if diff ≥ IdleHysteresisBytes:
      pool += candidate
      LentIdle[id_i] = candidate
    else:
      pool += last                // 阈值内波动, 保持上周期的借出量

pool = max(pool, 0)

防止误借: 速率不可用的 pod 的 request 不计入闲置,
          否则正在满速发送但计数回退的 pod 会被误借。
阈值内保持: 观测噪声不导致 pool 无意义波动, 累积漂移超阈值后单周期追平。

──── Step 3: 加权目标 ────

totalWeight = Σ wanters的weight_i
  weight_i = request_i  if request_i > 0
           = 1           if request_i = 0 (bestEffortWeight)

for each pod:
  target_i = lower_i
  if wantsMore_i AND totalWeight > 0:
    share_i = pool × weight_i / totalWeight      // 128 位 mulDiv
    target_i = lower_i + share_i
  target_i = min(target_i, limit_i)               // 封顶 limit
  target_i = max(target_i, 1)                     // 至少 1

──── 数学含义 ────
target_i = lower_i + borrow_pool × w_i / Σw_{wants}
clamp to [max(1, lower_i), limit_i]

按 request_i 加权:
  request 大的 pod 在争用时借到更多份额
  best-effort 以 weight=1 参与, 不被完全冻结

──── Step 4: 四象限收敛 ────

hasSurplus = (int64(C) - int64(reserved)) > 0   // 真实空余(不含闲置借用)
needReclaim = 存在 pod 满足:
  request_i > 0 AND CurrentEff_i < request_i AND wantsMore_i

for each pod:
  eff_i = convergeStep(CurrentEff_i, target_i, lower_i,
                       hasSurplus, needReclaim, pr)
  eff_i = clamp(eff_i, [lower_i, limit_i])
  eff_i = max(eff_i, 1)

──── convergeStep 四象限 ────

          │ cur=0 (新pod)  │ target>cur      │ target<cur
──────────┼────────────────┼─────────────────┼────────────────
          │ 直接到 target  │ hasSurplus=true │ needReclaim=true
          │                │ → α_up 快升    │ → 直接到 target
  行为    │ (冷启动到位)   │                │  (1周期收回)
          │                │ hasSurplus=false│ needReclaim=false
          │                │ → α 慢升       │ → α 慢降
          │                │                │  (再平衡防振荡)

数学:
  cur=0:           eff = target

  target>cur:
    α_eff = α_up   if hasSurplus   // 快升, 默认 100%
          = α      otherwise       // 慢升, 默认 50%
    step = (target - cur) × α_eff / 100
    eff  = cur + max(step, 1)

  target<cur:
    if needReclaim: eff = target   // 保 request, 直接跳到 target
    else:                          // 再平衡
      step = (cur - target) × α / 100
      eff  = cur - max(step, 1)    // 实际实现: 确保 progress

最终 clamp:
  eff = max(eff, lower_i)   // 不低于下界
  eff = min(eff, limit_i)   // 不超 limit
  eff = max(eff, 1)         // 严格正 (数据面不变量)
```

### 5.6 四象限不对称收敛策略

`convergeStep` 将当前 eff_bps（`cur`）向目标值（`target`）收敛一步。核心原则：**带宽给出可以犹豫（慢爬），带宽收回必须果断（一步归还）**。收敛方向 × 争抢状态决定步长策略：

| 方向 | 场景 | α | 策略 | 含义 |
| ---- | ---- | ------ | ---- | ---- |
| 上升 + 有真实剩余 | `hasSurplus=true`（节点有空余容量） | `AlphaUp`（100%） | 快速爬坡 | 节点确实有未分配的空闲容量，可以快速抢占，没人会来要回去 |
| 上升 + 有争抢 | `hasSurplus=false`（靠借别人 idle request） | `Alpha`（50%） | 慢步上升 | 借来的带宽随时可能被 reclaim，慢爬以防震荡 |
| 下降 + 需要 reclaim | `needReclaim=true`（有 request Pod 还没拿到保证带宽） | — | 一步到位降到 target | borrower 必须立即释放，1 周期恢复保证 |
| 下降 + 重新平衡 | `needReclaim=false` | `Alpha`（50%） | 慢步下降 | 只是常规收敛调整，不急，用慢步避免速率剧烈波动 |

特殊路径：新 Pod（`CurrentEff == 0`）直接跳到 target，不走慢爬——有 request 的 Pod 一上来就要拿到保证带宽，best-effort Pod 冷启动直接拿到可用份额，等不了多周期慢爬。

**hasSurplus 的判定**：`int64(C) - int64(reserved) > 0`，即节点容量扣除所有下界之和后仍有余量。这反映的是 **真正未归属的空闲容量**，不含 idle request——借用 idle request 本质上是争抢（对方随时可能 reclaim），所以必须用慢步。

**needReclaim 的判定**：存在任一 request Pod 满足 `Request > 0 && CurrentEff < Request && wantsMore`。此时 borrower 一步跳到 target 归还带宽，保证 request Pod 的带宽在最坏情况下也能在 1 周期内恢复，远优于 `ReclaimCycles`（2）上界。

### 5.7 mulDiv — 128 位防溢出乘法 ([controller_alloc.go:231](/pkg/datapath/linux/bandwidth/controller_alloc.go#L231))

```
mulDiv(a, b, d) → a × b / d  (128-bit intermediate)

hi, lo = bits.Mul64(a, b)      // a×b 拆成 hi:lo 128 位

if hi == 0:                    // 未溢出, 普通除法
    return lo / d
if hi >= d:                    // 防御分支 (不应在正常场景触发)
    return a / d * b           // lossy fallback
q, _ = bits.Div64(hi, lo, d)  // 128/64 位除法
return q
```

需要 128 位的原因是：100Gbps 节点上 `pool × weight ≈ (1.25e10) × (1.25e10) ≈ 1.56e20 > 2^64 ≈ 1.84e19`。

## 算法场景用例

以下场景演示 `AllocateEffBps` 在不同输入下的完整计算过程。所有场景共用固定参数：

| 参数 | 值 | 说明 |
|------|-----|------|
| `Capacity` (C) | 1,000 MB/s | 节点可分配总带宽 |
| `BestEffortPct` | 5 | best-effort 地板占 C 的 5% = 50 MB/s |
| `Alpha` | 50 | 慢步长 50% |
| `AlphaUp` | 100 | 快步长 100% |
| `SaturatedPct` (β) | 90 | 饱和率阈值 90% |
| `BacklogThreshN` | 1,000,000 ns (1 ms) | EDT 积压主信号阈值 |
| `IdleHysteresisPct` | 4 (0~50) | 迟滞百分比 (C×pct/100); 0=关闭 |

文中数字以 MB/s 为单位（1 MB = 1,000,000 bytes），算法内部以 bytes/sec 计算。

### 场景 1：纯 best-effort 冷启动（地板分发）

两个 best-effort pod 同时上线，无历史流量，所有字段为初始零值。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff |
|-----|---------|-------|----------|-----------|------------|
| A   | 0       | C     | 0        | 0         | 0          |
| B   | 0       | C     | 0        | 0         | 0          |

**Step 1 下界**
```
beCount = 2
floorTotal = 1,000 × 5% = 50 MB/s
floorShare = 50 / 2 = 25 MB/s
lower A = 25 MB/s, lower B = 25 MB/s
```

**Step 2 借用池**
```
reserved = 25 + 25 = 50 MB/s
pool = 1,000 − 50 = 950 MB/s
idle: 无 request>0 的 pod, 不添加
pool = 950 MB/s
```

**Step 3 加权目标**
```
A wantsMore: BacklogNS=0(否), CurrentEff=0(否) → false
B wantsMore: 同上 → false
totalWeight = 0 (无 wanters)
target A = lower A = 25 MB/s
target B = lower B = 25 MB/s
```

**Step 4 四象限收敛**
```
hasSurplus = 1,000 − 50 = 950 > 0 → true
needReclaim = false

convergeStep A: cur=0 → eff = target = 25 MB/s  (cold start)
convergeStep B: cur=0 → eff = target = 25 MB/s
```

**结果:** `eff = [25, 25]`。两个 be pod 均分地板 25 MB/s。验证了**冷启动 cur=0 一步到位**和**地板均分**行为。

---

### 场景 2：request pod 冷启动 + best-effort 饱和借用

request pod A 新上线；best-effort pod B 已运行并饱和（压到地板上限）。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff |
|-----|---------|-------|----------|-----------|------------|
| A   | 600     | C     | 0        | 0         | 0          |
| B   | 0       | C     | 25       | 0         | 25         |
| C   | 0       | C     | 0        | 0         | 25         |

**Step 1 下界**
```
beCount = 2
floorShare = 50 / 2 = 25 MB/s
lower = [600, 25, 25]
```

**Step 2 借用池**
```
reserved = 600 + 25 + 25 = 650 MB/s
pool = 1,000 − 650 = 350 MB/s

idle:
  A: Request=600>0, !RateUnavailable, Observed=0<600 → pool += 600
  B, C: Request=0, 无 idle 贡献
pool = 350 + 600 = 950 MB/s
```

**Step 3 加权目标**

需求判定:
```
A: BacklogNS=0(否), CurrentEff=0(否) → false
B: BacklogNS=0(否), CurrentEff=25>0, Observed=25 ≥ 25×90%=22.5 → true (饱和辅信号)
C: BacklogNS=0(否), CurrentEff=25>0, Observed=0 ≥ 22.5(否) → false
```

```
totalWeight = bestEffortWeight(B) = 1

target A = lower A = 600 MB/s  (非 wanter)
target B = 25 + 950 × 1 / 1 = 975 MB/s  (clamp to C=1,000 ✓)
target C = lower C = 25 MB/s   (非 wanter)
```

**Step 4 四象限收敛**
```
hasSurplus = 1,000 − 650 = 350 > 0 → true
needReclaim = false  (没有 request deficient 且 wants 的 pod)

convergeStep A: cur=0 → eff = 600 MB/s (cold start)
convergeStep B: cur=25, target=975, target>cur, hasSurplus=true
  alpha = AlphaUp = 100
  step = (975−25) × 100/100 = 950
  eff B = 25 + 950 = 975 MB/s
convergeStep C: cur=25, target=25=cur → eff = 25 MB/s
```

**结果:** `eff = [600, 975, 25]`。A 立即获得 600 MB/s request 保证；B 通过饱和辅信号借到几乎全部余量（975）；C 无需求，只保留地板。验证了**冷启动直达 target** 和**饱和辅信号让活跃 be 借走闲置带宽**。

---

### 场景 3：争用 — 借用池加权分配

三个 pod 都有 EDT 积压（BacklogNS > 1ms），争用 50 MB/s 的小池。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff |
|-----|---------|-------|----------|-----------|------------|
| A   | 600     | C     | 600      | 2ms       | 600        |
| B   | 300     | C     | 300      | 2ms       | 300        |
| C   | 0       | C     | 20       | 1.5ms     | 50         |

**Step 1 下界**
```
beCount = 1 (C)
floorShare = 50 / 1 = 50 MB/s
lower = [600, 300, 50]
```

**Step 2 借用池**
```
reserved = 600 + 300 + 50 = 950 MB/s
pool = 1,000 − 950 = 50 MB/s
idle: A 600<600 否, B 300<300 否, C request=0 → 无闲置
pool = 50 MB/s
```

**Step 3 加权目标**

三个 pod 均有 EDT 积压,全都 wantsMore=true。

```
totalWeight = 600 + 300 + 1 = 901

target A = 600 + 50 × 600/901 = 600 + 33.3 = 633.3 MB/s
target B = 300 + 50 × 300/901 = 300 + 16.6 = 316.6 MB/s
target C = 50 + 50 × 1/901 = 50 + 0.05 ≈ 50.05 MB/s
```

**Step 4 四象限收敛**
```
hasSurplus = 1,000 − 950 = 50 > 0 → true
needReclaim = false  (A's CurrentEff=600=Request, B's CurrentEff=300=Request)

convergeStep A: cur=600, target=633.3, target>cur, hasSurplus=true
  alpha = AlphaUp = 100, step = 33.3, eff A = 633.3 MB/s
convergeStep B: cur=300, target=316.6, target>cur, hasSurplus=true
  step = 16.6, eff B = 316.6 MB/s
convergeStep C: cur=50, target=50.05, target>cur, hasSurplus=true
  step = max(0.05, 1) = 1 (保证正向推进), eff C = 51 MB/s
```

**结果:** `eff = [633.3, 316.6, 51]`。池按 request 加权分配：A (600/901) 拿大头，B (300/901) 拿中份，C (best-effort weight=1) 只拿到 1 MB/s 增量。验证了**加权比例分配**和**best-effort 以 weight=1 参与争用**。

---

### 场景 4：闲置 request 借用 + 吃满 C 下慢升

Pod A 的 request=800 但只用了 400，400 闲置借出。A 既无 EDT 积压也不饱和
（没顶到自己的 eff 天花板，不想要更多），故退出借用者集合，400 闲置全部归 B。
由于 reserved=C，hasSurplus=false，B 的收敛使用 Alpha=50 慢步长。

注意：`Observed=400`（A 远未发满）与 `BacklogNS>阈值`（A 被限速、想发更多）语义
矛盾——一个 pod 不会同时"只发天花板的 50%"又"被天花板积压"。故本场景 A 取
`BacklogNS=0`，让 A 不 wantsMore、B 独占借用池，演示"借用方拿走全部供方闲置、
慢步收敛"的稳态路径。若 A 真有积压（即 A 也在抢），则退化为场景 3 的加权争用。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff |
|-----|---------|-------|----------|-----------|------------|
| A   | 800     | C     | 400      | 0         | 800        |
| B   | 200     | C     | 200      | 2ms       | 200        |

**Step 1 下界**
```
lower = [800, 200]
```

**Step 2 借用池**
```
reserved = 800 + 200 = 1,000 = C
pool = 1,000 − 1,000 = 0
idle:
  A: Request=800>0, !RateUnavailable, Observed=400<800 → pool += 400
  B: 200<200 否
pool = 400 MB/s
```

**Step 3 加权目标**

需求判定:
```
A: BacklogNS=0(否), CurrentEff=800>0, Observed(400) ≥ 800×90%=720?(否) → false
   (A 只发 400，远未顶到 eff=800 天花板，不想要更多 → 退出借用者集合)
B: BacklogNS=2ms>1ms → true (被当前 eff 限速、有积压)
```

```
totalWeight = 200  (仅 B 是 wanter；A 退出，其 400 闲置全部进入 pool 归 B)

target A = lower A = 800 MB/s  (非 wanter)
target B = 200 + 400 × 200/200 = 200 + 400 = 600 MB/s
           → 未超 limit=C=1,000，不 clamp → 600 MB/s
```

**Step 4 四象限收敛**
```
hasSurplus = 1,000 − 1,000 = 0 → false
needReclaim = false  (A.CurrentEff=800≥Request=800；B.CurrentEff=200=Request)

convergeStep A: cur=800, target=800=cur → eff = 800 MB/s
convergeStep B: cur=200, target=600, target>cur, hasSurplus=false
  alpha = Alpha = 50
  step = (600−200) × 50/100 = 200
  eff B = 200 + 200 = 400 MB/s
```

**结果（第一周期）:** `eff = [800, 400]`。B 一步从 200 爬到 400（慢步 50% 走掉
400 差距的一半）。后续周期 B 仍顶满 eff 发送、仍有 backlog，target 维持 600，
每周期走剩余差距的一半：400 → 500 → 550 → 575 → 587.5 → … 收敛到 **600**。
稳态 `eff = [800, 600]`：A 拿自己的 request 800（实发 400，400 闲置），B 借走
全部 400 闲置，收敛到 600。验证了**闲置 request 注入借用池**、**供方退出借用者
集合后闲置全归借用方**、以及**无真实余量时慢步长收敛**。

**为何 B 上不到 600 以上：** pool 的大小只由供方（A）的实际闲置 `Request−Observed`
决定，与借用方（B）的需求强度无关。A 只闲置 400，B 最多借 400，这是 HTB 借用模型
的物理上限——供方不发，借方拿不到。若 B 的突发需求超过 600，需等 A 闲置更多
（A 发得更少）或 A 下线释放 request，单靠算法无法凭空扩大 pool。响应速度由 α=50%
决定：从 200 爬到 ~575 约需 4–5 个周期（≈1s @200ms 周期），这是"慢爬防 reclaim
震荡"与"快速响应突发"的权衡点。

---

### 场景 5：回收（needReclaim）— 请求者收回带宽

本场景独立演示 needReclaim 回收路径，不承接其他场景。稳态快照：节点带宽已被
两个 request pod 占满（reserved=C），B 长期借走了大量带宽（CurrentEff=600 远超
其 Request=200），A 此刻既 deficient（CurrentEff=700 < Request=800）又想要更多
（满 demand 发送），需要把借出的带宽收回来。此条件触发 needReclaim，迫使 B 一步
归还，保护 A 的 request 保证。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff |
|-----|---------|-------|----------|-----------|------------|
| A   | 800     | C     | 800      | 0.5ms ⚡  | 700        |
| B   | 200     | C     | 200      | 2ms       | 600        |

⚡ A 的 BacklogNS=0.5ms < 1ms，主信号不触发；但 `Observed(800) ≥ CurrentEff(700)×90%=630` → **饱和辅信号**触发 wantsMore。

**Step 1 下界**
```
lower = [800, 200]
```

**Step 2 借用池**
```
reserved = 1,000 = C
pool = 0
idle: A 800<800 否, B 200<200 否
pool = 0
```

**Step 3 加权目标**
```
A wants (饱和辅信号) ✓, B wants (backlog) ✓
totalWeight = 800 + 200 = 1,000
target A = 800 MB/s (lower, 池为 0)
target B = 200 MB/s (lower, 池为 0)
```

**Step 4 四象限收敛**
```
hasSurplus = 1,000 − 1,000 = 0 → false

needReclaim = A 满足: Request>0, CurrentEff(700)<Request(800), wantsMore(true) → true!

convergeStep A: cur=700, target=800, target>cur
  hasSurplus=false → alpha = Alpha = 50
  step = (800−700) × 50/100 = 50
  eff A = 700 + 50 = 750 MB/s

convergeStep B: cur=600, target=200, target<cur, needReclaim=true
  → 直接跳到 target, eff B = 200 MB/s
```

**结果:** `eff = [750, 200]`。B 一步释放 400 MB/s（从 600 跳到 200），立即归还
全部借用的带宽；A 慢升 50 回到 750（后续周期继续爬回 800）。验证了 **needReclaim
让借用者一步跳回 target**（第 4 象限下行 + reclaim 分支），保证 request 的回收在
**单周期内完成**——B 在一个周期内就被压回保证线 200，A 的 request 保证不被长期
违反，远优于 `ReclaimCycles=2` 的上界。注意 needReclaim 只作用于下行路径（B 被压
回），A 自身的恢复仍走慢升，因为带宽给出可以犹豫、带宽收回必须果断。

---

### 场景 6：RateUnavailable 保护

Pod A 的 `sent_bytes` 计数器回退（`cur < prev`），Observed=0 且 RateUnavailable=true。此时不能把 A 的 request 当作闲置借出。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff | RateUnavailable |
|-----|---------|-------|----------|-----------|------------|-----------------|
| A   | 800     | C     | 0        | 0         | 800        | true            |
| B   | 200     | C     | 200      | 2ms       | 200        | false           |

**Step 1 下界**
```
lower = [800, 200]
```

**Step 2 借用池**
```
reserved = 1,000 = C
pool = 0
idle: A Request=800>0, RateUnavailable=true → 跳过！不借出
      B 200<200 否
pool = 0
```

**Step 3 加权目标**
```
A wants: BacklogNS=0(否), CurrentEff>0 && Observed(0) ≥ 800×90%=720(否) → false
B wants: BacklogNS=2ms>1ms → true
totalWeight = 200

target A = lower A = 800 MB/s (非 wanter)
target B = lower B = 200 MB/s (池为 0)
```

**Step 4 四象限收敛**
```
hasSurplus = false, needReclaim = false
convergeStep: cur=target → eff=target
eff A = 800 MB/s, eff B = 200 MB/s
```

**结果:** `eff = [800, 200]`。若 RateUnavailable 不保护，Step 2 会把 A 的 800 MB/s request 当闲置借给 B（`pool += 800−0`），导致 A 的 request 保证短暂失效。验证了 **RateUnavailable 阻止误借**。

---

### 场景 7：饱和辅信号 + 双 pod 同步回收

两 request pod 的 EDT 积压均低于阈值（0.5ms < 1ms），但观测速率显示它们正在压迫当前上限（辅信号触发）。双方都有闲置 request 可借出，但也都想借更多。

| Pod | Request | Limit | Observed | BacklogNS | CurrentEff |
|-----|---------|-------|----------|-----------|------------|
| A   | 600     | C     | 550      | 0.5ms     | 500        |
| B   | 400     | C     | 350      | 0.5ms     | 350        |

**Step 1 下界**
```
lower = [600, 400]
```

**Step 2 借用池**
```
reserved = 1,000 = C
pool = 0
idle: A 550<600 → pool += 50, B 350<400 → pool += 50
pool = 100 MB/s
```

**Step 3 加权目标**

需求判定（主信号均不触发）:
```
A: CurrentEff=500>0, Observed=550 ≥ 500×90%=450 → true (饱和辅信号)
B: CurrentEff=350>0, Observed=350 ≥ 350×90%=315 → true (饱和辅信号)
```

```
totalWeight = 600 + 400 = 1,000

target A = 600 + 100 × 600/1000 = 600 + 60 = 660 MB/s
target B = 400 + 100 × 400/1000 = 400 + 40 = 440 MB/s
```

**Step 4 四象限收敛**
```
hasSurplus = 1,000 − 1,000 = 0 → false

needReclaim = A 满足: Request>0, CurrentEff(500)<Request(600), wantsMore(true) → true!

convergeStep A: cur=500, target=660, target>cur, hasSurplus=false
  alpha = Alpha = 50
  step = (660−500) × 50/100 = 80
  eff A = 500 + 80 = 580 MB/s

convergeStep B: cur=350, target=440, target>cur, hasSurplus=false
  alpha = 50
  step = (440−350) × 50/100 = 45
  eff B = 350 + 45 = 395 MB/s
```

**结果:** `eff = [580, 395]`。A lending 50 但借回 60（净 +10），B lending 50 但借回 45（净 −5）。加权分配向高 request 倾斜。双方均为慢步长 50% 收敛——尽管 needReclaim=true，但回收方向是向上（target > cur），needReclaim 只影响下行路径。验证了**饱和辅信号在无 EDT 积压时仍能触发需求**以及 **needReclaim 只在下行路径生效**。

---

### 场景 8：供方 Observed 跨 request 边界振荡（已知局限）

本场景演示一个已知的稳态振荡风险，**不是期望行为，而是当前算法的局限**。
A 的应用层流量在 Request=800 附近周期性抖动（Observed 在 700~900 间跨边界），
导致 A 的 idle request 在"有/无"之间阶跃跳变，pool 与 B 的 target 随之大幅跳变，
B 被激发出明显振荡。B 始终想多发（backlog>1ms）。

跨边界两周期的对比：

| 周期 | A.Observed | idle (Request−Observed) | pool | A wantsMore | totalWeight | target_B |
|------|------------|-------------------------|------|-------------|-------------|----------|
| T1   | 700 (<800) | 100                     | 100  | 否          | 200         | **300**  |
| T2   | 900 (≥800) | 0                       | 0    | 否          | 200         | **200**  |

> A 在两个周期都不 wantsMore：Observed(700/900) 相对 CurrentEff(=800，被 lower 兜底)
> 不构成饱和（900≥720 触发饱和？— 见下文边界讨论），且 A 未被限速故无 backlog。
> 简化起见此处取 A 稳定退出 wanter，pool 全归 B。target_B = 200 + pool×200/200。

**问题剖析：**

```
pool = (C − Σlower) + Σ max(0, Request_i − Observed_i)
                     ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^
                     这一项在 Observed_A 跨越 Request=800 时发生阶跃：
                       Observed_A < 800 → 贡献 (800 − Observed_A) > 0
                       Observed_A ≥ 800 → 贡献 0
```

与场景 4 中 A.Observed 稳定在 400（idle 恒为 400，pool 连续）不同，本场景 idle 在
0 与 100 之间**阶跃跳变**。阶跃比连续波动危险得多：

- **target_B 在 200~300 间阶跃**，而非连续缓变；
- B 的 cur 被反复拽上拽下：T1 target=300 慢升，T2 target=200 慢降（needReclaim=false
  因 A 不 deficient，走 α=50% 慢降），下一个 T1 又升……若 A 的抖动频率接近控制周期，
  B 会出现明显的速率起伏，且每个周期 eff 都变化、写回 diff 过滤无法拦截，振荡透传到
  datapath。

**更糟的边界情况：** 当 Observed_A 略低于 800 且 A 的 CurrentEff 因某种原因被压到
接近 Observed 时，A 可能间歇性触发饱和辅信号（`Observed ≥ CurrentEff×90%`），
在 wanter 集合中**进进出出**。此时 totalWeight 在 200（仅 B）与 1000（A+B）间跳变，
target_B 在"独占 pool"与"按 200/1000 加权分 pool"间**大幅跳变**（可差数倍），
这是最易激发 B 大幅振荡的模式。

**与场景 4 的区别：** 场景 4 的 A.Observed=400 远离 Request，idle 恒定，pool 连续，
B 仅在稳态附近微抖 ±25 且被 α 衰减不发散；本场景 A.Observed 跨越 Request，idle 阶跃，
B 的 target 阶跃跳变，慢步 EMA 对阶跃的抑制远弱于对连续波动的抑制。

**缓解方向（见下节"已知局限与调优建议"）：** per-lender pool 迟滞（默认 4%）已实现
消除阈值内波动；剩余跨 Request 边界阶跃可考虑"连续 N 周期低于 request 才借出"去抖动，
或调小 `ConvergeAlphaPct` 压制跟随振荡幅度。

---

**场景覆盖矩阵:**

| 场景 | Step 1 | Step 2 | Step 3 | Step 4 象限 | 核心验证点 |
|------|--------|--------|--------|-------------|-----------|
| 1 | be 地板均分 | 池无闲置 | 无 wanter | cur=0→target | 冷启动, 地板分发 |
| 2 | request+be 混合 | 闲置注入 | 饱和信号, 单 wanter | cur=0, hasSurplus→快升 | 饱和辅信号, 冷启动 |
| 3 | be 地板 x1 | 池无闲置 | 三 wanters 加权 | hasSurplus→快升 | 加权比例分配, be weight=1 |
| 4 | request 直配 | 闲置注入, reserved=C | 单 wanter(B 独占 pool) | hasSurplus=false→慢升 | 闲置借用, 供方退出后闲置全归借方, 慢步长 |
| 5 | request 直配 | 无闲置 | 无池可借 | needReclaim→下行直跳 | 回收, 饱和辅信号, 借方一步归还 |
| 6 | request 直配 | RateUnavailable 跳过闲置 | 单 wanter 无池 | cur=target→不动 | RateUnavailable 保护 |
| 7 | request 直配 | 双闲置注入 | 双 wanters 加权 | needReclaim+上行→慢升 | 饱和辅信号, needReclaim 方向性 |
| 8 | request 直配 | idle 跨边界阶跃 | 单 wanter, target 阶跃 | 慢升/慢降交替 | 已知局限: 供方 Observed 跨 request 边界激发借方振荡 |

## 已知局限与调优建议

本算法是闭环反馈控制器，稳态平滑性取决于参数与负载形态。以下为已识别的局限及对应
调优方向，供现场调参时参考。

### 局限 1：供方 Observed 跨 request 边界激发借方振荡（场景 8）

**现象：** 当某 request pod 的 Observed 在 Request 附近来回跨越时，其 idle request
在"有/无"间阶跃跳变，pool 与借用方 target 随之阶跃，借用方被激发明显振荡。阶跃比
连续波动更难被慢步 EMA 抑制，且每周期 eff 都变化，写回 diff 过滤无法拦截，振荡透传
到 datapath。最糟情况是供方在 wanter 集合中进进出出，totalWeight 跳变导致借用方
target 差数倍。

**已实现的缓解：**

- **per-lender pool 迟滞**（`IdleHysteresisPct`，默认 4%）：每个 lender 独立维护
  `lastLentIdle`，当前周期 candidate idle 与上周期值比较，差值不超过 `C × pct / 100`
  时保持上周期值不变。消除观测噪声导致的 pool 无意义波动。`IdleHysteresisPct=0` 关闭。
  对应实现：[controller_alloc.go:153-184](/pkg/datapath/linux/bandwidth/controller_alloc.go#L153)。

**剩余未缓解：**

- **供方在 wanter 集合中进出的 totalWeight 跳变**：迟滞无法拦截跨 Request 边界的
  阶跃，因为 pod 进入/退出 wanter 集合本身改变 totalWeight，与 idle 值连续性无关。
  此为已知非目标（non-goal），如需缓解可考虑"连续 N 周期低于 request 才借出"去抖动。
- **不改代码的现场调参**：调小 `ConvergeAlphaPct`（如 25）可把跟随振荡幅度再压一半，
  代价是整体收敛变慢；对阶跃型振荡效果有限，治标不治本。

### 局限 2：借用方稳态微抖（场景 4 稳态附近）

**现象：** 供方 Observed 在远低于 request 处小幅连续波动（不跨边界）时，pool 连续
波动，借用方在稳态附近会以约 `pool波动幅度 × Alpha/100` 的幅度微抖。默认 α=50% 时
微抖幅度约为 pool 波动的一半，不发散但非零。

**缓解方向：**

- 现状通常可接受（±25/600 ≈ 4%）。
- 对稳态平滑敏感的业务可调小 `ConvergeAlphaPct`（如 20–30），微抖幅度按比例下降，
  代价是收敛变慢、突发需求响应延迟增大。

### 局限 3：借用方响应速度与稳态平滑的权衡

**现象：** α=50% 让借用方从 request 爬到 target 约需 4–5 个周期（≈1s @200ms 周期）。
突发需求下可能不够及时；调大 α 加快响应但牺牲稳态平滑（更易振荡）。

**缓解方向：**

- 这是"慢爬防 reclaim 震荡"与"快速响应突发"的根本权衡，无两全解。
- 现场可按业务突发性在 `ConvergeAlphaPct`（1–100）范围内调优：突发型负载偏大、
  稳态型负载偏小。
- 若需兼顾，可考虑"目标远高于当前且 pool 充裕时用更快步长"的自适应步长——但会与
  reclaim 防震荡冲突，属未来增强，非当前实现。

### 参数调优速查

| 参数 | 默认 | 调大效果 | 调小效果 | 主要权衡 |
| --- | --- | --- | --- | --- |
| `ConvergeAlphaPct` | 50 | 收敛加快，但稳态微抖/阶跃振荡幅度增大 | 稳态更平滑，但收敛变慢、突发响应延迟 | 响应速度 ↔ 稳态平滑 |
| `ConvergeAlphaUpPct` | 100 | 冷启动更快到位 | 冷启动更平缓 | 冷启动速度 ↔ 突发冲击 |
| `BacklogThresholdNS` | 1ms | 主信号更难触发，借用方更难借到 | 更易触发，借用方更激进 | 抗抖动 ↔ 需求灵敏度 |
| `BandwidthControlPeriodMS` | 200 | 控制更迟钝、开销更小 | 控制更精细、dump 开销更大 | 响应粒度 ↔ 开销 |

> 注：以上局限与调优方向均基于当前实现（[controller_alloc.go](pkg/datapath/linux/bandwidth/controller_alloc.go)）。
> per-lender pool 迟滞（`IdleHysteresisPct`，默认 4%）已用于消除阈值内噪声。
> 若现场观测到振荡超出可接受范围，优先按局限 1 的"跨边界去抖动"方向增强（需新增
> "连续 N 周期"跨周期计数状态）。

## 控制面↔数据面交互

### 6.1 交互媒介

唯一的共享状态：**`cilium_throttle` BPF map**（Hash 类型）。

| 方向 | 字段 | 谁读 | 谁写 | 时机 |
|------|------|------|------|------|
| 控制面→数据面 | `bps`, `eff_bps`, `request`, `prio`, `t_horizon_drop` | 数据面 `edt_sched_departure` | 控制面 reconciler | statedb 变更触发 |
| 数据面→控制面 | `sent_bytes`, `t_last` | 控制面 `reconcileCycle` | 数据面 `edt_sched_departure` | 每包放行时 |

### 6.2 read-modify-write 保护 ([ops.go](pkg/maps/bwmap/ops.go))

reconciler 每次触发 Update 时不能全量覆盖 map value，否则数据面正在维护的 `t_last` 和 `sent_bytes` 会被清零。

```
throttleOps.Update(entry):
  1. key = EdtId{entry.EndpointID}
  2. cur = map.Lookup(key)
  3. if cur 存在:
       entry = entry.withDatapathFields(cur.TimeLast, cur.SentBytes)
     // 保留数据面字段, 只将控制面字段写入 map
  4. inner.Update(ctx, entry)   // 写回完整 56B
```

### 6.3 时钟域一致性

```
数据面: ktime_get_ns() = CLOCK_MONOTONIC      (BPF helper)
控制面: unix.ClockGettime(CLOCK_MONOTONIC)     (Go syscall)

backlog = info->t_last - now
t_last 由数据面写 (monotonic)
now    由控制面读 (monotonic)
```

**必须同域**。如果用 `time.Now().UnixNano()`（CLOCK_REALTIME），backlog 恒为 0 — 因为 rewind 和 NTP 调整会破坏差值。

### 6.4 eff_bps=0 不变量

```
数据面: rate = info->eff_bps ? : info->bps

语义:
  eff_bps > 0 → 使用控制器的动态天花板
  eff_bps == 0 → 回退静态 bps (限速/不限速取决于 bps 是否配了)

不变量:
  控制器一旦接管某 pod, 每周期必须写正 eff_bps (严格 > 0)
  受管 best-effort pod (bps=limit=C, 回退=不限速) 至少拿到 floor share
  eff_bps=0 严格只表示"未托管"
```

## 兼容性设计

| 场景 | 机制 | 行为 |
|------|------|------|
| 未配 request | `request=0` | best-effort, 有地板防饿死 |
| 未配 limit | `effectiveLimit(0, C)=C` | 不钳制 request |
| 未启 request flag | 控制器不注册 | `eff_bps` 始终为 0, 数据面回退 bps |
| C 探测失败 | 控制器跳过周期 | 保持纯 limit, 告警日志 + metric |
| request > limit | 不拒绝, 由算法 clamp | 控制器 clamp 到 limit |
| 计数回退 (cur<prev) | `RateUnavailable=true` | 该周期速率不可用, request 不外借 |
| 新旧版本升级 | map 56B 不变 | 旧 entry 的 eff_bps=0 → 回退 bps |
| 回滚 | 控制器不写 eff_bps | 自动退回纯 limit |
