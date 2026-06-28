# Comet Design Handoff

- Change: borrow-pool-idle-hysteresis
- Phase: design
- Mode: compact
- Context hash: 3fd9fdfae1a7da60c9cd9d31600249b89c9ac6dd53d509841681752db9a8af30

Generated-by: comet-handoff.sh

OpenSpec remains the canonical capability spec. This handoff is a deterministic, source-traceable context pack, not an agent-authored summary.

## openspec/changes/borrow-pool-idle-hysteresis/proposal.md

- Source: openspec/changes/borrow-pool-idle-hysteresis/proposal.md
- Lines: 1-27
- SHA256: f4d576f556be9e77d50b0c5ee0b6af620b185a266d55c79440568d9e55ec589f

```md
## Why

在 egress 带宽借用机制中，当 lender pod 的观测速率（Observed）在阈值内小幅波动时，pool 中的 idle contribution 随之起伏，导致借用方 B/C 的 eff_bps 被无意义地反复调整。虽然 convergeStep 的慢步长（Alpha=50%）能压制单周期跳变幅度，但无法消除持续小幅抖动引发的透传噪声。引入迟滞机制后，当 lender 的实际闲置变化量小于可配阈值时，pool 贡献保持不变，消除 B/C 的不必要振荡。

## What Changes

- 在 `AllocateEffBps` Step 2 中，对 lender pod 的 idle contribution（`Request − Observed`）增加阈值迟滞：当 candidate idle 与 `lastLentIdle` 的差值小于阈值时，保持 `lastLentIdle` 不变
- `rateController` 增加跨周期状态 `lastLentIdle`（per-endpoint map），追踪每个 lender 上周期实际借出的 idle 值
- `AllocParams` 增加迟滞阈值字段，通过 agent flag `--bandwidth-idle-hysteresis` 配置
- 代码改动范围为控制面 Go 代码，不涉及数据面 BPF

## Capabilities

### New Capabilities
（无新 capability — 本 change 是对现有 `egress-bandwidth-request` capability 的算法改进）

### Modified Capabilities
- `egress-bandwidth-request`: 借用闲置配额的行为从"每周期全额出借"变为"变化超过迟滞阈值时才出借"，需要更新「借用未达 request 的 pod 的闲置配额」场景的交互动作描述

## Impact

- `pkg/datapath/linux/bandwidth/controller_alloc.go` — `AllocateEffBps` Step 2 的 pool 计算逻辑
- `pkg/datapath/linux/bandwidth/controller_cycle.go` — `rateController` 新增 `lastLentIdle` 跨周期状态
- `pkg/datapath/linux/bandwidth/controller.go` — `AllocParams` 新增迟滞阈值字段
- `pkg/datapath/types/bandwidth.go` — 新增 `BandwidthIdleHysteresisFlag` + config 字段 + 默认值 + 校验
- `pkg/datapath/linux/bandwidth/controller_alloc_test.go` — 新增加迟滞场景测试
- `openspec/specs/egress-bandwidth-request/spec.md` — delta spec 更新借用行为
```

## openspec/changes/borrow-pool-idle-hysteresis/design.md

- Source: openspec/changes/borrow-pool-idle-hysteresis/design.md
- Lines: 1-58
- SHA256: b72b30d6b89630c600ce5ff4213cd68a3356a3809d9ae3788b14744c95017a83

```md
## Context

当前 `AllocateEffBps` Step 2 每周期直接使用 `Request − Observed` 作为 idle contribution 加入 pool。当 lender pod 的 Observed 在阈值内小幅波动时（如真实需求 350，但观测在 300~400 间抖动），idle contribution 随之起伏，导致借用方 B/C 的 target 被无意义地反复调整。

虽然 `convergeStep` 的慢步长（Alpha=50%）能衰减单周期跳变幅度，但当 lender 抖动频率接近控制周期时，跳变持续发生，步长只能缩幅不能消除。场景 4 (闲置借用) 的 pool 波动是正常行为，但场景 8 的"跨 request 边界阶跃"虽不在此次范围内，"连续小幅抖动"则是本次要解决的问题。

## Goals / Non-Goals

**Goals:**
- 消除 lender 单周期观测噪声导致的 B/C eff_bps 无意义波动
- 保持 O(1) 复杂度（不引入乘除法，不增加控制周期开销）
- 新增一个可配参数，现场可调
- 零容量浪费：稳态时全部 idle 正常出借

**Non-Goals:**
- 不解决跨 request 边界阶跃（架构 doc 场景 8，属于 EMA+去抖的范围）
- 不修改数据面 BPF
- 不修改 needReclaim 路径
- 不修改 convergeStep 四象限收敛逻辑
- 不处理新 pod 冷启动特例

## Decisions

### Decision 1: Pool 迟滞（Per-Lender lastLentIdle）而非静态系数或 EMA

| 方案 | 抑制抖动 | 稳态容量浪费 | 响应真实变化 | 复杂度 |
|:--|:--:|:--:|:--:|:--:|
| 静态系数 (×80%) | 仅缩幅 20% | 长期 20% 固定浪费 | 立即 | 1 行 |
| **Pool 迟滞（本 Design）** | ✅ 完全消除阈值内抖动 | **零** | 超阈值立即 | ~15 行 + 跨周期字段 |
| EMA 平滑 | ✅ 完全平滑 | 跟随滞后 | 半衰期 ~2 周期 | ~20 行 + 跨周期字段 |

Pool 迟滞在"最小改动"和"零容量浪费"两个维度上最优，且物理含义最清晰。

### Decision 2: 阈值以节点带宽百分比计算

以 `C × hysteresisPct / 100` 作为迟滞阈值，比绝对值 bytes/sec 更适应不同带宽节点：

- 100 MB/s 节点（低端设备）→ 4% = 4 MB/s
- 1000 MB/s 节点（标准 10Gbps）→ 4% = 40 MB/s
- 12500 MB/s 节点（100Gbps）→ 4% = 500 MB/s

默认 4%，可通过 `--bandwidth-idle-hysteresis-percent` flag 配置（范围 0~50）。

### Decision 3: 跨周期状态挂在 rateController 上

`rateController` 已有 `prevBytes map[uint16]uint64`，再加一个 `lastLentIdle map[uint16]uint64` 遵循相同模式：key=epID，按 endpoint 生命周期清理。新增状态不持久化到 statedb，仅在内存中随控制周期维护。

选择不持久化到 statedb 的原因：
- 不是关键状态：丢失后下周期 candidate 从 0 起步，首周期直接更新，行为等价于"无迟滞"一周期
- 避免 statedb 读/写锁开销
- rateController 已有的 prevBytes 也是内存状态，保持一致

## Risks / Trade-offs

- **[跟踪误差]** lender 真实需求在 |threshold| 内缓慢偏移时，pool 会锁定在上周期的 lastLentIdle。误差上界为 threshold bytes/sec，当真实偏移累积超过阈值后单周期追平。这是用"可接受的误差上限"换"零虚假波动"。
- **[起步行为]** 新 pod 或无历史状态的 lender 首周期 lastLentIdle=0，candidate 直接作为 lent 值写入，行为等价于当前"全额出借"。非特例处理。
- **[needReclaim 兼容]** needReclaim 触发时 borrower 一步归还，与 pool 计算路径无关，迟滞不影响。
- **[阈值粒度过大]** 若阈值设置超过 lender.request，少量闲置会因慢速漂移被延迟借出。默认 4% 远小于 request（通常 ≥ C×10%），安全。
```

## openspec/changes/borrow-pool-idle-hysteresis/tasks.md

- Source: openspec/changes/borrow-pool-idle-hysteresis/tasks.md
- Lines: 1-25
- SHA256: b6eec0ed1bea9cfaeafe41d2ec65b29115ab6df796fffd43d0bca36de7f769bd

```md
## 1. AllocParams 与配置项

- [ ] 1.1 AllocParams 增加 IdleHysteresisBytes 字段
- [ ] 1.2 types/bandwidth.go 增加 IdleHysteresisPct 配置项 + Default 5 值 + 校验（0~50）
- [ ] 1.3 controller.go 中构造 AllocParams 时从 Config 计算 IdleHysteresisBytes（C × hysteresisPct / 100）

## 2. 跨周期状态

- [ ] 2.1 rateController 增加 `lastLentIdle map[uint16]uint64` 字段
- [ ] 2.2 rateController.forget 中清理 lastLentIdle
- [ ] 2.3 runCycle 中处理首周期（lastLentIdle 不存在时用 candidate 直接初始化）

## 3. AllocateEffBps Step 2 迟滞

- [ ] 3.1 将 AllocParams.IdleHysteresisBytes 传入 AllocateEffBps（修改签名或从 AllocParams 直接读取）
- [ ] 3.2 替换 Step 2 中 `pool += int64(p.Request - p.Observed)` 为迟滞逻辑：计算 candidate，与 lastLentIdle 比较，决定保持/更新
- [ ] 3.3 将各 pod 的 lentIdle 写回 out/lastLentIdle 供下周期使用

## 4. 测试

- [ ] 4.1 新增测试：单 lender 阈值内波动，pool idle 贡献不变
- [ ] 4.2 新增测试：单 lender 跨阈值时更新
- [ ] 4.3 新增测试：多 lender 独立维护互不干扰
- [ ] 4.4 新增测试：lastLentIdle 清理验证（endpoint 删除后 forget）
- [ ] 4.5 运行全部现有测试，确保无回归
```

## openspec/changes/borrow-pool-idle-hysteresis/specs/egress-bandwidth-request/spec.md

- Source: openspec/changes/borrow-pool-idle-hysteresis/specs/egress-bandwidth-request/spec.md
- Lines: 1-24
- SHA256: f2be3f09190d329bf34343d31961309c475b81542b6c3a153e7f8004155c8f17

```md
## MODIFIED Requirements

### Requirement: 动态借用与收回计算 eff_bps
系统 SHALL 在每个控制周期为每个受管 pod 计算一个有效天花板 eff_bps，并满足：eff_bps 始终位于 [request, limit] 区间内（best-effort pod 的下界为防饿死保底值而非 0）。计算 SHALL 优先将节点的空闲带宽（C 减去所有 pod 已用量）分配给有超发需求的 pod，且任何 pod 的 eff_bps 不得超过其自身 limit。多个想要更多带宽的 pod 之间 SHALL 按各自 request 加权瓜分可借用带宽（best-effort 以一个小的非零权重参与）。当一个 request pod 的实际速率低于其 request 时，其闲置配额的借出量 SHALL 应用迟滞平滑：相邻周期借出量的变化不超过可配阈值时保持借出量不变。

#### Scenario: 从全局余量借用
- **WHEN** pod B 的实际速率接近其当前 eff_bps 且存在未被任何 pod 使用的带宽（C − Σ实际用量 > 0）
- **THEN** 控制器 SHALL 提高 B 的 eff_bps，优先消耗全局余量，但不超过 B 的 limit

#### Scenario: 借用未达 request 的 pod 的闲置配额（迟滞平滑）
- **WHEN** 全局余量不足，且存在配置了 request 的 pod A 实际速率低于其 request（有闲置保证配额），同时 pod B 想要更多带宽
- **THEN** 控制器 SHALL 计算 A 的 candidate idle（Request − Observed），将该值与前一周期的实际借出量比较；若差值绝对值小于可配迟滞阈值，SHALL 保持借出量不变；若差值达到或超过阈值，SHALL 更新借出量并差额计入 pool，允许 B 借用

#### Scenario: 多个 pod 按 request 加权瓜分
- **WHEN** 多个想要更多带宽的 pod 同时竞争同一份可借用带宽
- **THEN** 控制器 SHALL 按各 pod 的 request 比例分配借用份额，使 request 大的 pod 借到更多，best-effort pod 以小权重获得非零份额

#### Scenario: request pod 恢复发送时快速收回借出带宽
- **WHEN** 之前未用满 request 的 pod A 实际速率回升、需要其 request，而其闲置 request 已被 B 借走
- **THEN** 控制器 SHALL 在一个有界的硬上界周期数（N，可配，建议 1–2）内降低借用方 B 的 eff_bps 完成收回，使 A 重新获得至多其 request 的带宽，违约窗口不超过 N 个周期；迟滞机制不阻碍收回路径——A 的实际速率大幅回升时 candidate idle 变化必然超过阈值，单周期释放

#### Scenario: eff_bps 不超过自身 limit
- **WHEN** 控制器为任意 pod 计算 eff_bps
- **THEN** 计算结果 SHALL 不超过该 pod 的 limit，也 SHALL 不低于该 pod 的 request（best-effort 为保底值）
```

