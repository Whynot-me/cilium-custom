# Verification Report: borrow-pool-idle-hysteresis

## Summary

| Dimension | Status |
|-----------|--------|
| Completeness | 14/14 tasks complete, 1 requirement covered |
| Correctness | 1/1 requirement implemented, 4 scenarios verified |
| Coherence | 3/3 design decisions followed |

## Completeness

### Task Completion
- [x] 1.1 AllocParams 增加 IdleHysteresisBytes 字段 → `controller_alloc.go`
- [x] 1.2 types/bandwidth.go 增加 IdleHysteresisPct 配置项 + Default 4 + 校验（0~50）→ `bandwidth.go`
- [x] 1.3 controller.go 中构造 IdleHysteresisBytes → `controller.go`
- [x] 2.1 rateController lastLentIdle 字段 → `controller_cycle.go`
- [x] 2.2 forget 清理 → `controller_cycle.go`
- [x] 2.3 runCycle 首周期处理 → `controller_cycle.go`
- [x] 3.1 IdleHysteresisBytes 通过 AllocParams 传入 → 已有字段
- [x] 3.2 Step 2 迟滞逻辑 → `controller_alloc.go:153-184`
- [x] 3.3 lentIdle 写回 → LentIdle map 原地修改
- [x] 4.1 阈值内波动测试 → `controller_alloc_test.go`
- [x] 4.2 跨阈值更新测试 → `controller_alloc_test.go`
- [x] 4.3 多 lender 独立测试 → `controller_alloc_test.go`
- [x] 4.4 forget 清理测试 → `controller_alloc_test.go`
- [x] 4.5 回归验证 → 22 tests all PASS

### Spec Coverage
- Delta spec requirement "闲置配额的借出量 SHALL 应用迟滞平滑" → ✅ Implemented in Step 2 hysteresis

## Correctness

### Requirement Mapping

| 需求 | 实现 | 状态 |
|------|------|------|
| 迟滞阈值可配（0~50%），默认 4% | `BandwidthConfig.IdleHysteresisPct` + flag + validate | ✅ |
| 阈值以 C × pct / 100 计算 | `controller.go` line 171 | ✅ |
| candidate idle 与 lastLentIdle 比较，阈值内保持 | Step 2 hysteresis (diff < threshold → pool += last) | ✅ |
| 超阈值更新 | Step 2 hysteresis (diff >= threshold → pool += candidate, update map) | ✅ |
| 首周期直接初始化 | `!hasLast` branch in Step 2 | ✅ |
| forget 清理 lastLentIdle | `controller_cycle.go:forget` + runCycle batch cleanup | ✅ |
| 零容量浪费 | 阈值仅控制更新，不限制出借总量 | ✅ |

### Scenario Coverage

| Scenario | 实现 | 测试 |
|----------|------|------|
| 单 lender 阈值内波动 | Step 2 keep branch | `TestIdleHysteresis_WithinThreshold` |
| 单 lender 跨阈值更新 | Step 2 update branch | `TestIdleHysteresis_CrossThreshold` |
| 多 lender 独立 | Per-lender map tracking | `TestIdleHysteresis_MultiLender` |
| forget 清理 | `forget(epID)` | `TestIdleHysteresis_ForgetCleanup` + `TestLastLentIdle_Forget` |

## Coherence

### Design Decision Adherence

| Design Decision | Implementation | Status |
|----------------|---------------|--------|
| D1: Pool 迟滞（Per-Lender lastLentIdle） | `rateController.lastLentIdle map[uint16]uint64` | ✅ |
| D2: 阈值以节点带宽百分比计算 | `IdleHysteresisPct`, capacity * pct / 100 | ✅ |
| D3: 状态挂在 rateController 上 | `controller_cycle.go` struct field | ✅ |

### Code Pattern Consistency
- `lastLentIdle` follows same pattern as existing `prevBytes` (map[uint16]uint64, initialized in newRateController, cleaned in forget)
- AllocParams fields use consistent types (uint64 for bytes, map[uint16]uint64 for per-endpoint state)
- Tests follow existing naming convention `TestXxx_Yyy`

## Issues

No CRITICAL, WARNING, or SUGGESTION issues found.

## Final Assessment

All checks passed. Ready for archive.
