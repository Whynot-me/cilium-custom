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
