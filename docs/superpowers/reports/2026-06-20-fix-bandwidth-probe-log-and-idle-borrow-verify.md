# 验证报告：fix-bandwidth-probe-log-and-idle-borrow

- 日期：2026-06-20
- 类型：hotfix（preset 路径）
- 验证模式：light（3 代码文件、无 delta spec、行为修复）
- 分支：feature/20260620/edt-bandwidth-request-guarantee

## 轻量验证（6 项）

| # | 检查项 | 结果 |
|---|--------|------|
| 1 | tasks.md 全部任务完成 | ✅ 4/4 |
| 2 | 改动文件与 tasks 一致 | ✅ controller.go / controller_alloc.go / controller_cycle.go + 2 测试文件 |
| 3 | 编译通过 | ✅ `go build ./pkg/datapath/linux/bandwidth/` exit 0 |
| 4 | 相关测试通过 | ✅ `go test ./pkg/datapath/linux/bandwidth/ ./pkg/datapath/types/`（含新增 2 测试）全绿 |
| 5 | 无安全问题 | ✅ 无硬编码密钥、无新增 unsafe；gofmt -l 空、go vet 通过 |
| 6 | 代码审查 | ⏭️ review_mode=off（hotfix 默认），按预设跳过自动代码审查 |

结论：无 CRITICAL/IMPORTANT 问题，可进入归档。

## 修复验证（根因消除）

- **R4**：`controller_alloc.go` 闲置 request 借出条件已加 `!p.RateUnavailable` 守卫；`controller_cycle.go` 在 `sampleRate` 判定计数回退时置 `RateUnavailable=true`。新增 `TestAlloc_CounterResetDoesNotLendRequest` 证明回退 pod 的 request 不被借出（借得严格少于 valid 情况）。
- **S3**：`controller.go` 探测失败路径改走 `probeLogDecision` 状态机，连续失败静默、仅首次失败 Warn、恢复 Info；`probe_failures_total` metric 仍每次计数。新增 `TestProbeLogDecision` 覆盖首次失败/连续失败/恢复/持续成功四态。

## 偏差与接受项

无。review_mode=off 为 hotfix 预设默认，已在第 6 项记录；其余检查全部通过。
