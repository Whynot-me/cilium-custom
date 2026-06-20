## Why

Cilium 1.17 的带宽管理只支持 egress *limit*（EDT 限速天花板）：每个 pod 配置一个固定 `bps`，数据面据此做 earliest-departure-time 起整形。它无法在节点带宽紧张时为关键业务保证一个*最小*带宽（request），也无法在带宽空闲时把闲置配额借给需要的 pod。结果是关键业务可能被挤占，而空闲带宽又得不到充分利用。

本变更在现有 EDT limit 基础上增加 egress *request* 语义与动态借用/收回算法：紧张时保证 request，空闲时最大化利用，并在数个控制周期内收敛。

## What Changes

- 新增**节点带宽控制器**（Go）：周期性（100ms–1s，可配置）观测每个 pod 的实际发送速率，按借用/收回算法计算每 pod 的有效天花板 `eff_bps`（介于 request 与 limit 之间），写回 BPF map。
- **扩展 `edt_info` 结构体**（复用现有 `pad` 空间，map 大小与现有 entry 布局兼容）：新增 `eff_bps`（控制器动态写回的有效速率）、`request`（最小保证带宽）、以及 `sent_bytes` 累计字节计数器（数据面观测速率用）。
- **数据面按 `eff_bps` 发包**：`edt_sched_departure` 改用 `eff_bps` 计算 delay；`eff_bps` 为 0 时回退到 `bps`，保证未被控制器接管的 pod 行为不变（**兼容性保留**）。新增每包对 `sent_bytes` 的累加。
- **借用/收回算法**：想超发的 pod（B）优先从 `C − Σrequest` 的全局余量借；不足时再借未用满 request 的 pod（A）的闲置部分，但 B 不得超过自身 limit；A 恢复发送时 B 在数个周期内归还。
- **best-effort 处理**：未配置 request/limit 的 pod 取 request=0、limit=C，可随意使用空闲带宽，被 request pod 抢占时保留一个最小保底值，不被饿死。
- 新增配置入口：pod 的 request 通过新注解（沿用现有 egress-bandwidth 注解作为 limit）；节点可分配带宽 `C` 由**自动探测网卡链路速率**得到，再乘以一个**可配置系数**（< 1，为 host 自身流量预留余量），系数通过新 agent flag 配置。

## Capabilities

### New Capabilities
- `egress-bandwidth-request`: 节点级 egress 带宽的 request 保证与动态借用/收回——控制器观测速率、计算 `eff_bps`、写回 map；数据面按 `eff_bps` 整形并维护字节计数；request/limit/C 的配置入口；best-effort 防饿死。

### Modified Capabilities
<!-- 现有 openspec/specs/ 为空，无既有 capability 的 spec 级行为被修改。现有 egress limit 行为以兼容方式保留，纳入新 capability 的兼容性需求中描述。 -->

## Impact

- **BPF 数据面**：`bpf/lib/common.h`（`struct edt_info`）、`bpf/lib/edt.h`（`edt_sched_departure`）、`pkg/datapath/alignchecker`（Go↔C 结构对齐校验）。
- **Go 控制面**：`pkg/maps/bwmap`（`EdtInfo`、`Edt`、table/reconciler）、`pkg/datapath/linux/bandwidth`（manager、新增节点带宽控制器与周期循环、新 flag）、`pkg/datapath/types`（BandwidthConfig）。
- **配置/注解**：新增 egress-bandwidth-request pod 注解；节点可分配带宽 C 经网卡链路速率自动探测 × 可配置系数得到（新 agent flag 控制系数）。
- **非目标 / 不受影响**：调度器准入（保证 Σrequest ≤ C，假定由外部保证）；ingress 方向；BBR 路径；XDP 路径（EDT 仅作用于 skb 路径）。
- **兼容性**：未配置 request 的既有 pod 行为不变；map 大小不变，旧 entry 可平滑读取。
