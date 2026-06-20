# 验证报告：edt-bandwidth-request-guarantee

- 日期：2026-06-20
- 验证模式：full（任务 21、capability 1、变更文件 34）
- 分支：feature/20260620/edt-bandwidth-request-guarantee
- base-ref：0db95967f554c95ee21a1fb7268bb5785e563d9d

## 摘要

| 维度 | 结果 |
|------|------|
| 完整性 (Completeness) | tasks.md 21/21、plan 21/21 全部完成；7 个需求全部实现 |
| 正确性 (Correctness) | 7/7 需求有实现 + 测试覆盖；27 个 scenario 均有对应代码/测试 |
| 一致性 (Coherence) | 实现符合 Design Doc D1–D8 与 proposal 目标；无 spec↔design 矛盾 |

最终结论：**无 CRITICAL / IMPORTANT 遗留问题，可进入归档。**

## 验证证据（新鲜运行）

- Go 测试（count=1）：`pkg/datapath/linux/bandwidth`、`pkg/maps/bwmap`、`pkg/datapath/types`、`pkg/datapath/alignchecker` 全部 `ok`。
- alignchecker：对新编译的 `bpf_alignchecker.o` 真实校验 Go↔C `edt_info` 对齐，PASS（非 skip）。
- 数据面 BPF：`bpf_lxc.o`/`bpf_host.o`/`bpf_overlay.o` 以 `-Werror` + `ENABLE_BANDWIDTH_MANAGER` 编译通过。
- edt 数据面单测：`bpf/tests/edt_test.c` 4 个 CHECK 经 BPF_PROG_RUN（sudo）全 PASS。
- C2 回归：`TestPrivilegedThrottleOpsPreservesDatapathFields` 真实 map 往返，PASS。
- daemon 全量构建：`go build ./pkg/datapath/... ./daemon/...` exit 0。
- 安全扫描：diff 无硬编码密钥；无新增 unsafe（仅测试 `unsafe.Sizeof`）。

## 需求 → 实现 → 测试 映射

1. **Egress request 与 limit 配置** → `BandwidthConfig`(flags+Validate)、`capacity.go`(C=sysfs×k)、`EgressBandwidthRequest` 注解 → `bandwidth_test.go`、`capacity_test.go`。
2. **每 pod 实际发送速率观测** → 数据面 `sent_bytes` 累加 + `sampleRate`（计数回退防御）→ `edt_test.c`、`controller_sample_test.go`。
3. **需求判定** → `PodState.wantsMore`（EDT 积压主 + 饱和率辅）→ `controller_alloc_test.go`。
4. **动态借用与收回 eff_bps** → `AllocateEffBps`（HTB 借用池 + request 加权 + mulDiv 防溢出 + 保 request 收回）→ `controller_alloc_test.go`（借用/加权 3:1/收回/高带宽溢出）。
5. **best-effort 抢占与防饿死** → 全局百分比地板 + eff 恒正不变量 → `controller_alloc_test.go`（地板/恒正）。
6. **收敛性** → 四象限非对称步长（冷启动快升/争用慢/保 request 1 周期收回）→ `controller_alloc_test.go`（冷启动/收回）。
7. **数据面按 eff_bps 整形并保持兼容** → `edt_sched_departure` `eff_bps?:bps`、drop 不计 sent_bytes、map 56B 不变 → `edt_test.c`（4 子测试）、`bwmap_test.go`（size+offset）。

## 一致性检查

- Design Doc D1–D8 决策全部落地（需求判定、HTB 借用池、地板、四象限收敛、statedb 写回、C 探测、数据面字段、边界规则）。
- Spec Patch（design 阶段对 delta spec 的补充：需求判定/冷启动/收回/sysfs 来源/eff_bps>0）均已在实现与测试中体现，design doc 与 delta spec 无矛盾。
- handoff_hash 与初始记录不同，因 design 阶段按流程回写了 Spec Patch（已知且预期），非未追踪漂移。

## 审查历史（thorough 模式，5 个真实 bug 全修 + 回归）

- Phase 1：测试缺字段偏移断言 → 补 offset 断言。
- Phase 2：drop 路径误计 sent_bytes（Critical）→ 计数移到转发尾部 + drop 回归测试。
- Phase 4 算法：uint64 溢出(>34Gbps)、reclaim 几何衰减不收敛、hasSurplus 误判争用 → mulDiv 128 位 / 保 request 1 周期收回 / hasSurplus 取真实空余。
- 最终全分支：C1 时钟域不一致(backlog 恒 0)、C2 写回清零数据面字段 → monotonic 时钟 / throttleOps read-modify-write + 真实 map 回归测试。

## 偏差与接受项

无。所有 CRITICAL/IMPORTANT 审查发现均已修复，无接受偏差。

## 备注

- 调度器准入（Σrequest ≤ C）按 proposal 明确为非目标，假定外部保证；不在本次验证范围。
- 算法收敛参数（α/α_up/β/backlog_thresh）当前硬编码于控制器，仅 floor% 暴露为 flag；属可后续增强项，不影响正确性。
