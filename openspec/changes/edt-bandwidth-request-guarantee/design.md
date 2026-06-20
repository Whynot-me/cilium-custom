## Context

Cilium 1.17 的带宽管理实现了基于 EDT（earliest departure time）的 egress *limit*。控制面 `pkg/datapath/linux/bandwidth` 将 pod 的 limit 写入 statedb `Table[Edt]`，reconciler 同步到 BPF map `cilium_throttle`（key=`edt_id`，value=`edt_info`）。数据面 `bpf/lib/edt.h` 的 `edt_sched_departure` 用 `edt_info.bps` 计算每包的 departure time 实现整形。

关键现状约束：
- `struct edt_info`（`bpf/lib/common.h`）已有 `__u32 pad_32` + `__u64 pad[3]` 共约 28 字节保留空间，可在不改 map entry 大小的前提下放置新字段；Go 侧 `EdtInfo`（`pkg/maps/bwmap/bwmap.go`）与 C 侧通过 `alignchecker` 强制对齐。
- 数据面整形完全依赖 `info->bps`；无任何 per-pod 实际吞吐观测。
- limit 配置经 pod 注解 `kubernetes.io/egress-bandwidth` + priority，流经 `UpdateBandwidthPolicy` → `UpdateBandwidthLimit`。

## Goals / Non-Goals

**Goals:**
- 在保留现有 limit 行为的前提下，新增 request（最小保证）语义与动态借用/收回算法。
- 控制器周期性（100ms–1s 可配）观测每 pod 实际速率，计算 `eff_bps ∈ [request, limit]` 写回 map。
- 数据面按 `eff_bps` 整形，`eff_bps==0` 时回退 `bps`，保证兼容。
- best-effort（request=0）可被抢占但有最小保底，不饿死；需求变化数周期内收敛。

**Non-Goals:**
- 调度器准入阶段（保证 Σrequest ≤ C），假定由外部保证。
- ingress 方向、BBR 算法本身、XDP 路径。

## Decisions

- **速率观测：BPF 累计字节计数器。** 在 `edt_info` 复用 pad 空间新增 `sent_bytes`，数据面每包累加；控制器读相邻周期差值算速率。理由：最准确、与现有 EDT 路径天然对齐、不扩 map。备选（复用现有 metrics map / endpoint 统计）精度与粒度不确定，被否。
- **有效速率写回：新增 `eff_bps` 字段，不复用 `bps`。** 数据面 `eff_bps>0` 用 `eff_bps`，否则回退 `bps`。理由：保留 limit 兼容性与可回滚性；`bps` 仍表达 limit 语义。
- **配置入口：新 pod 注解（request）+ 自动探测节点带宽 C。** limit 沿用现有注解。节点可分配带宽 C 由自动探测出口网卡链路速率 S 后乘以可配置系数 k∈(0,1] 得到（C = S × k），(1−k)×S 留给 host 自身流量；k 通过新 agent flag 配置。理由：链路速率随环境变化，写死易出错；系数化预留 host 余量比绝对值更鲁棒、可移植。备选（直接 flag 配死 C）被否——需人工按节点网卡维护，易漂移。
- **控制器形态：在 `pkg/datapath/linux/bandwidth` 内新增周期控制循环（cell + ticker）**，读 map 统计、跑分配算法、经现有 statedb/reconciler 或直接 map 更新写回 `eff_bps`。具体写回路径在 `/comet-design` 阶段细化。

## Risks / Trade-offs

- [借用/归还振荡] → 收敛采用有界步长 / 平滑（如逐步逼近目标而非突变），在 Design Doc brainstorming 细化防抖策略。
- [best-effort 饿死] → 保留可配最小保底值，分配算法对其设下界。
- [BPF 计数器并发/回绕] → 控制器对计数回退（重置/重建 entry）做防御，速率视为不可用而非负值。
- [链路速率探测不可靠/网卡多] → 探测失败时退回纯 limit 行为并告警；多出口网卡/聚合口的链路速率取值策略留待 Design Doc 决策。
- [Go↔C 结构不同步] → 依赖 alignchecker，新增字段须同时改 Go/C 并过对齐校验。
- [多 A/多 B 公平性] → 公平权重策略（按 request 比例 / 等分）留待 Design Doc 决策。

## Migration Plan

- 字段以 pad 复用方式新增，map 大小不变，升级后旧 entry 平滑读取；未配置 request 的 pod 与未启用 C flag 时保持纯 limit 行为。
- 回滚：控制器不写 `eff_bps`（保持 0）即自动退回现有 limit 行为。

## Open Questions

- 借用/归还的收敛步长与防抖具体算法（数周期收敛的精确定义）。
- 多 A/多 B 场景的公平分配权重。
- best-effort 最小保底值的默认值与配置方式。
- `eff_bps` 写回走 statedb reconciler 还是控制器直接更新 map。
- 链路速率探测的具体来源（netlink ethtool link speed / Devices table）与多出口网卡场景的 C 取值策略。
