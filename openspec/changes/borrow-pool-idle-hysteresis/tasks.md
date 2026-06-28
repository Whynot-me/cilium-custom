## 1. AllocParams 与配置项

- [x] 1.1 AllocParams 增加 IdleHysteresisBytes 字段
- [x] 1.2 types/bandwidth.go 增加 IdleHysteresisPct 配置项 + Default 4 值 + 校验（0~50）
- [x] 1.3 controller.go 中构造 AllocParams 时从 Config 计算 IdleHysteresisBytes（C × hysteresisPct / 100）

## 2. 跨周期状态

- [x] 2.1 rateController 增加 `lastLentIdle map[uint16]uint64` 字段
- [x] 2.2 rateController.forget 中清理 lastLentIdle
- [x] 2.3 runCycle 中处理首周期（lastLentIdle 不存在时用 candidate 直接初始化）

## 3. AllocateEffBps Step 2 迟滞

- [x] 3.1 将 AllocParams.IdleHysteresisBytes 传入 AllocateEffBps（修改签名或从 AllocParams 直接读取）
- [x] 3.2 替换 Step 2 中 `pool += int64(p.Request - p.Observed)` 为迟滞逻辑：计算 candidate，与 lastLentIdle 比较，决定保持/更新
- [x] 3.3 将各 pod 的 lentIdle 写回 out/lastLentIdle 供下周期使用

## 4. 测试

- [ ] 4.1 新增测试：单 lender 阈值内波动，pool idle 贡献不变
- [ ] 4.2 新增测试：单 lender 跨阈值时更新
- [ ] 4.3 新增测试：多 lender 独立维护互不干扰
- [ ] 4.4 新增测试：lastLentIdle 清理验证（endpoint 删除后 forget）
- [ ] 4.5 运行全部现有测试，确保无回归
