# Brainstorm Summary

- Change: borrow-pool-idle-hysteresis
- Date: 2026-06-28

## 确认的技术方案

**Pool 迟滞（Per-Lender lastLentIdle）**：在 `AllocateEffBps` Step 2 中，对每个 lender pod 的 idle contribution 做阈值迟滞。当前周期 candidate = Request − Observed，与 `lastLentIdle[epID]` 比较：差值绝对值 < 阈值时保持借出量不变；≥ 阈值时更新为 candidate。迟滞阈值通过 `IdleHysteresisPct` 计算（C × pct / 100），默认 4%，范围 0~50。

**跨周期状态**：`rateController.lastLentIdle map[uint16]uint64`，与 `prevBytes` 同模式管理。首周期（epID 不存在）直接使用 candidate 初始化，等价于全额出借。forget 时清理对应 key。

## 关键取舍与风险

- **跟踪误差**：lender 真实需求在阈值内缓慢偏移时，pool 锁定在上周期值，误差上界为 threshold，超阈值后单周期追平
- **起步行为**：首周期 lastLentIdle=0 → candidate 直接写入，等价于原全额出借
- **needReclaim 兼容**：迟滞仅影响 pool 计算路径，needReclaim 不受影响
- **零容量浪费**：阈值不限制稳态出借总量，仅过滤抖动

## 测试策略

- 4 个新增测试：单 lender 阈值内波动 / 跨阈值更新 / 多 lender 独立 / forget 清理
- 全部现有测试无回归

## Spec Patch

已在 open 阶段写入 `specs/egress-bandwidth-request/spec.md`，更新了"借用未达 request 的 pod 的闲置配额"场景描述，补充迟滞平滑行为。
