---
comet_change: borrow-pool-idle-hysteresis
role: technical-design
canonical_spec: openspec
archived-with: 2026-06-28-borrow-pool-idle-hysteresis
status: final
---

# Pool 迟滞：消除 lender 观测噪声导致的借用方震荡

## 问题

`AllocateEffBps` Step 2 每周期直接使用 `Request − Observed` 作为 idle contribution 加入 pool。当 lender pod 的 Observed 因测量噪声在阈值内小幅波动时，pool 中的 idle 值随之起伏，导致借用方的 eff_bps 被无意义地反复调整。

虽然 `convergeStep` 的慢步长（Alpha=50%）能缩幅，但不能消除持续抖动。

## 方案：Per-Lender 迟滞

### 核心算法

Step 2 现有逻辑：

```go
pool += int64(p.Request - p.Observed)
```

替换为：

```go
candidate := int64(p.Request - p.Observed)
if last, ok := lastLentIdle[p.ID]; !ok {
    // 首周期：candidate 直接作为借出量
    pool += candidate
    lastLentIdle[p.ID] = candidate
} else {
    diff := candidate - last
    if diff < 0 {
        diff = -diff
    }
    if diff >= threshold {
        // 变化超阈值：更新
        pool += candidate
        lastLentIdle[p.ID] = candidate
    } else {
        // 变化未超阈值：保持上周期值
        pool += last
    }
}
```

### 阈值计算

```
IdleHysteresisBytes = C × IdleHysteresisPct / 100
```

- `C` = 节点总带宽 bytes/sec（已在 AllocParams 中）
- `IdleHysteresisPct` = 可配百分比，默认 4，范围 0~50
- `0` = 关闭迟滞（等价于原逻辑）

### 数据流

```
                          runCycle()
                              │
                    ┌─────────▼──────────┐
                    │  cycleInput (C,    │
                    │  pod states, etc)  │
                    └────────┬───────────┘
                             │
                    ┌────────▼───────────┐
                    │  AllocateEffBps    │
                    │  Step 2: 迟滞逻辑  │
                    │  reads/writes      │
                    │  lastLentIdle[]    │
                    └────────┬───────────┘
                             │
                    ┌────────▼───────────┐
                    │  output: eff_bps   │
                    │  + lastLentIdle[]  │
                    └────────────────────┘
                              │
                    ┌─────────▼──────────┐
                    │  rateController    │
                    │  retains           │
                    │  lastLentIdle[]    │
                    │  for next cycle    │
                    └────────────────────┘
```

### 状态管理

`rateController` 新增字段：

```go
type rateController struct {
    prevBytes    map[uint16]uint64 // 已有，周期 delta 计算
    lastLentIdle map[uint16]uint64 // 新增，跨周期 idle 迟滞
}
```

生命周期：
- **创建**：runCycle 中首次访问 epID 时自动初始化
- **更新**：AllocateEffBps Step 2 中超阈值时写入
- **清理**：forget(epID) 中 delete
- **持久化**：不持久化到 statedb，仅内存

## 配置项

| 字段 | 类型 | 默认 | 范围 | 说明 |
|------|------|------|------|------|
| `IdleHysteresisPct` | int | 4 | 0~50 | 节点带宽百分比，0=关闭 |

Flag 名称：`--bandwidth-idle-hysteresis-percent`

## 涉及文件

| 文件 | 改动 |
|------|------|
| `pkg/datapath/types/bandwidth.go` | BandwidthConfig +IdleHysteresisPct, Validate, Flags, Default |
| `pkg/datapath/linux/bandwidth/controller.go` | AllocParams +IdleHysteresisBytes, 构造时从 Config 计算 |
| `pkg/datapath/linux/bandwidth/controller_cycle.go` | rateController +lastLentIdle, forget 清理, runCycle 传参 |
| `pkg/datapath/linux/bandwidth/controller_alloc.go` | AllocateEffBps Step 2 迟滞逻辑 |
| `pkg/datapath/linux/bandwidth/controller_alloc_test.go` | 4 个新测试用例 |

## 风险与缓解

| 风险 | 影响 | 缓解 |
|------|------|------|
| 跟踪误差 | lender 需求在阈值内缓慢漂移时 pool 锁定 | 误差上界=threshold，累积超阈值后单周期追平 |
| 阈值过大 | 闲置出借延迟 | 默认 4% << request（通常 ≥10%），max=50% 有校验 |
| needReclaim 竞争 | 迟滞可能延迟收回 | 回收走独立路径，迟滞不影响 |
| 起步行为 | 新 pod 首周期无 lastLentIdle | candidate 直接写入，等价于全额出借 |
