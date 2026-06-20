## Context

修复 `edt-bandwidth-request-guarantee` DFX 评审发现的 S3（日志刷屏）和 R4（计数回退误借）两处缺陷。均为局部行为修复，不改变对外 spec 行为。

## Goals / Non-Goals

**Goals:**
- 探测失败日志退避：连续失败不刷屏，仅状态变化时记录。
- 计数回退保护：observed 不可用的 request pod 不被误判为闲置可借。

**Non-Goals:**
- 不改借用/收回/防饿死的核心算法语义。
- 不动数据面、不改配置接口。

## Decisions

### S3：探测状态退避日志
- 在 `bandwidthController` 增加一个 `probeOK bool` 字段记录上一周期探测结果。
- 探测失败：仅当上一周期为成功（或首次）时打 Warn；否则静默。`probe_failures_total` metric 仍每次 +1。
- 探测恢复：上一周期失败、本周期成功时打一条 Info「探测恢复」。
- 备选（限流器/时间退避）被否：状态机更简单、确定性强，无需额外时间依赖。

### R4：区分 observed=0 与 observed 不可用
- `cycleInput` 增加 `rateValid bool`：`sampleRate` 返回 `ok=false`（计数回退）时为 false。
- `runCycle` 把该标志透传到 `PodState`（新增 `RateUnavailable bool` 或复用一个语义字段）。
- `AllocateEffBps` 计算闲置 request 时：`if p.Request>0 && rateValid && observed<request { pool += request-observed }`。回退 pod（rateValid=false）跳过，不贡献闲置借出，避免误借。
- 备选（回退时把 observed 当作等于 request）被否：会完全不借该 pod 的真实闲置，过于保守；用显式 valid 标志更准确。

## Risks / Trade-offs

- [回退周期借用偏保守] → 仅影响计数回退的单个周期，下周期 observed 恢复后正常借用，可接受。
- [新增字段穿透多层] → cycleInput→PodState→AllocateEffBps 三处同步，已有单测覆盖，改动小。

## Migration Plan

- 纯行为修复，无状态/接口迁移。回退即恢复旧行为。

## Test Strategy

- 单测：探测失败日志退避（连续失败只记一次、恢复记一次）——通过提取可测的状态判定函数验证。
- 单测：`AllocateEffBps` 在某 request pod rateValid=false 时，其 request 不计入 borrow_pool（对比 rateValid=true 的借出差异）。
- 回归：现有 13 个 alloc 测试 + 采样/周期测试保持通过。

## Open Questions

- 无。
