# Implementation Tasks

> 注意：具体实现细节（借用算法、收敛策略、写回路径）将在 `/comet-design` 阶段的 Design Doc 中最终确定，本任务列表可能据此细化。

## 1. 数据结构扩展与对齐

- [x] 1.1 在 `bpf/lib/common.h` 的 `struct edt_info` 中复用 pad 空间新增 `eff_bps`、`request`、`sent_bytes` 字段，保持 entry 总大小不变
- [x] 1.2 在 `pkg/maps/bwmap/bwmap.go` 的 `EdtInfo` 同步新增对应字段（align tag 与 C 一致）
- [x] 1.3 更新 `pkg/datapath/alignchecker` 使 Go↔C 结构对齐校验通过
- [x] 1.4 运行 alignchecker 测试验证结构对齐

## 2. 数据面整形与计数

- [x] 2.1 修改 `bpf/lib/edt.h` 的 `edt_sched_departure`：`eff_bps>0` 用 `eff_bps`，否则回退 `bps`
- [x] 2.2 在数据面放行包时累加 `sent_bytes`（有效长度）
- [x] 2.3 验证未配置 request 的 pod 行为与现有 limit 一致（兼容性）

## 3. 配置入口

- [ ] 3.1 新增 egress request pod 注解定义与解析（沿用 egress-bandwidth 作为 limit）
- [ ] 3.2 实现节点可分配带宽 C：自动探测出口网卡链路速率，乘以可配置系数（新 agent flag，(0,1]）；探测失败时退回纯 limit 行为并告警
- [ ] 3.3 新增控制周期（100ms–1s）与 best-effort 最小保底值的配置项
- [ ] 3.4 将 request 经 `UpdateBandwidthPolicy`/`UpdateBandwidthLimit` 路径传入 `Table[Edt]`

## 4. 节点带宽控制器（借用/收回算法）

- [ ] 4.1 在 `pkg/datapath/linux/bandwidth` 新增周期控制循环（cell + ticker），按配置周期运行
- [ ] 4.2 实现每周期读取 `sent_bytes` 差值计算每 pod 实际速率（含计数回退防御）
- [ ] 4.3 实现借用/收回分配算法：全局余量优先 → 借 A 闲置 request → 不超自身 limit → A 恢复时归还
- [ ] 4.4 实现 best-effort 抢占与最小保底（防饿死）
- [ ] 4.5 实现收敛/防抖（有界步长，数周期内收敛）
- [ ] 4.6 将计算出的 `eff_bps` 写回 BPF map（经 statedb reconciler 或直接更新，按 Design Doc 决策）

## 5. 测试与验证

- [ ] 5.1 控制器算法单元测试：覆盖借用、归还、抢占防饿死、收敛四类验收场景
- [ ] 5.2 计数器回绕/重置边界测试
- [ ] 5.3 兼容性测试：未配置 request 的 pod 与未启用 C flag 时退回纯 limit 行为
- [ ] 5.4 构建 BPF 与 Go，运行相关测试套件，确认全部通过
