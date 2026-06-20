# Comet Design Handoff

- Change: edt-bandwidth-request-guarantee
- Phase: design
- Mode: compact
- Context hash: 0ae2db504a8a9cbbe6fd781a06e7f733d2e0ceabd283ade879a78294eb72ab17

Generated-by: comet-handoff.sh

OpenSpec remains the canonical capability spec. This handoff is a deterministic, source-traceable context pack, not an agent-authored summary.

## openspec/changes/edt-bandwidth-request-guarantee/proposal.md

- Source: openspec/changes/edt-bandwidth-request-guarantee/proposal.md
- Lines: 1-30
- SHA256: f3a684260e74d54c23564c7d0ab8e60d580632f6d823650ae9059360c8f21f2f

```md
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
```

## openspec/changes/edt-bandwidth-request-guarantee/design.md

- Source: openspec/changes/edt-bandwidth-request-guarantee/design.md
- Lines: 1-49
- SHA256: 874ca4c834735d9d091cf9acd443449743ec520221756e529b09fff9f87fdb05

```md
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
```

## openspec/changes/edt-bandwidth-request-guarantee/tasks.md

- Source: openspec/changes/edt-bandwidth-request-guarantee/tasks.md
- Lines: 1-39
- SHA256: 07263dab3ccd4a30afa6fee9c47e824db95c21fd4961937ed1b505f7ccfee66c

```md
# Implementation Tasks

> 注意：具体实现细节（借用算法、收敛策略、写回路径）将在 `/comet-design` 阶段的 Design Doc 中最终确定，本任务列表可能据此细化。

## 1. 数据结构扩展与对齐

- [ ] 1.1 在 `bpf/lib/common.h` 的 `struct edt_info` 中复用 pad 空间新增 `eff_bps`、`request`、`sent_bytes` 字段，保持 entry 总大小不变
- [ ] 1.2 在 `pkg/maps/bwmap/bwmap.go` 的 `EdtInfo` 同步新增对应字段（align tag 与 C 一致）
- [ ] 1.3 更新 `pkg/datapath/alignchecker` 使 Go↔C 结构对齐校验通过
- [ ] 1.4 运行 alignchecker 测试验证结构对齐

## 2. 数据面整形与计数

- [ ] 2.1 修改 `bpf/lib/edt.h` 的 `edt_sched_departure`：`eff_bps>0` 用 `eff_bps`，否则回退 `bps`
- [ ] 2.2 在数据面放行包时累加 `sent_bytes`（有效长度）
- [ ] 2.3 验证未配置 request 的 pod 行为与现有 limit 一致（兼容性）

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
```

## openspec/changes/edt-bandwidth-request-guarantee/specs/egress-bandwidth-request/spec.md

- Source: openspec/changes/edt-bandwidth-request-guarantee/specs/egress-bandwidth-request/spec.md
- Lines: 1-131
- SHA256: bfc02f6a7861639e64609456dfdad74833c78ec09175f8938a4c09badf82b9d1

[TRUNCATED]

```md
## ADDED Requirements

### Requirement: Egress request 与 limit 配置
系统 SHALL 允许为每个 pod 配置 egress 带宽的 request（最小保证速率）与 limit（速率天花板）。request 通过新的 pod 注解配置，limit 沿用现有 egress-bandwidth 注解。节点可分配带宽 C SHALL 由系统自动探测出口网卡的链路速率，再乘以一个可配置系数（取值范围 (0, 1]，默认预留余量给 host 自身流量）得到；该系数通过 agent flag 配置。未配置 request 的 pod，其 request SHALL 视为 0；未配置 limit 的 pod，其 limit SHALL 视为 C。

#### Scenario: pod 同时配置 request 与 limit
- **WHEN** 一个 pod 配置了 egress request 注解为 R 且 egress-bandwidth（limit）注解为 L（R ≤ L）
- **THEN** 控制器 SHALL 记录该 pod 的 request=R、limit=L，并据此参与带宽分配

#### Scenario: pod 仅配置 limit
- **WHEN** 一个 pod 只配置了 egress-bandwidth 注解而未配置 request 注解
- **THEN** 该 pod 的 request SHALL 被视为 0，limit 为注解值

#### Scenario: best-effort pod 未配置任何带宽注解
- **WHEN** 一个 pod 既未配置 request 也未配置 limit
- **THEN** 该 pod 的 request SHALL 为 0、limit SHALL 为节点可分配带宽 C

#### Scenario: 节点带宽 C 自动探测并按系数缩放
- **WHEN** 控制器启动或出口网卡链路速率变化
- **THEN** 控制器 SHALL 由 Devices table 选出 egress 设备（Selected=true），从 sysfs `/sys/class/net/<dev>/speed` 读取链路速率 S（多设备取速率之和），并以 C = S × 系数 作为可分配带宽总量，其中系数为配置的 (0, 1] 值，使 (1 − 系数) × S 的带宽预留给 host 自身流量

#### Scenario: 缩放系数可配置
- **WHEN** 管理员通过 agent flag 设置带宽缩放系数为 (0, 1] 区间内的某个值
- **THEN** 控制器 SHALL 使用该系数缩放探测到的链路速率；未设置时 SHALL 使用默认系数

#### Scenario: 链路速率无法探测
- **WHEN** 控制器无法自动探测到出口网卡的链路速率
- **THEN** 控制器 SHALL 保持纯 limit 行为且不进行动态分配，并记录告警

### Requirement: 每 pod 实际发送速率观测
系统 SHALL 周期性观测每个受管 pod 的实际 egress 发送速率，观测周期 SHALL 可配置且支持 100ms 到 1s 范围。速率观测 SHALL 基于数据面维护的累计发送字节计数器在相邻周期间的差值计算。

#### Scenario: 控制器按周期采样速率
- **WHEN** 一个控制周期结束
- **THEN** 控制器 SHALL 读取每个 pod 的累计发送字节，与上一周期的值求差，除以周期时长得到该 pod 的实际发送速率

#### Scenario: 观测周期可配置
- **WHEN** 管理员将控制周期配置为 100ms–1s 之间的某个值
- **THEN** 控制器 SHALL 以该周期运行观测与分配循环

#### Scenario: 计数器回绕或重置
- **WHEN** 某 pod 的当前累计字节小于上一周期记录值（计数器重置或 entry 重建）
- **THEN** 控制器 SHALL 将该周期的速率视为不可用或 0，不得产生负速率或异常分配

#### Scenario: 新建 pod 无历史速率
- **WHEN** 控制器首次接管一个 pod，尚无上一周期的累计字节用于计算速率
- **THEN** 控制器 SHALL 将其初始 eff_bps 设为 max(request, best-effort 地板份额)，不产生瞬时超订，之后按冷启动快升收敛

### Requirement: 需求判定（pod 是否想要更多带宽）
控制器 SHALL 在每个周期判定每个受管 pod 是否「想要更多带宽」，并仅让想要更多的 pod 参与空闲带宽的瓜分。判定 SHALL 以 EDT 积压（`t_last − now` 超过可配阈值）为主信号，以饱和率（实际速率 a 接近当前 eff_bps）为辅助信号。

#### Scenario: EDT 积压表明被限速
- **WHEN** 控制器采样时某 pod 的 `t_last − now` 超过配置的积压阈值
- **THEN** 控制器 SHALL 判定该 pod 想要更多带宽，使其参与 borrow_pool 瓜分

#### Scenario: 满足型 pod 不参与瓜分
- **WHEN** 某 pod 既无 EDT 积压也未达到饱和率阈值
- **THEN** 控制器 SHALL 判定该 pod 不需要更多带宽，不为其分配额外借用份额

### Requirement: 动态借用与收回计算 eff_bps
系统 SHALL 在每个控制周期为每个受管 pod 计算一个有效天花板 eff_bps，并满足：eff_bps 始终位于 [request, limit] 区间内（best-effort pod 的下界为防饿死保底值而非 0）。计算 SHALL 优先将节点的空闲带宽（C 减去所有 pod 已用量）分配给有超发需求的 pod，且任何 pod 的 eff_bps 不得超过其自身 limit。多个想要更多带宽的 pod 之间 SHALL 按各自 request 加权瓜分可借用带宽（best-effort 以一个小的非零权重参与）。

#### Scenario: 从全局余量借用
- **WHEN** pod B 的实际速率接近其当前 eff_bps 且存在未被任何 pod 使用的带宽（C − Σ实际用量 > 0）
- **THEN** 控制器 SHALL 提高 B 的 eff_bps，优先消耗全局余量，但不超过 B 的 limit

#### Scenario: 借用未达 request 的 pod 的闲置配额
- **WHEN** 全局余量不足，且存在配置了 request 的 pod A 实际速率低于其 request（有闲置保证配额），同时 pod B 想要更多带宽
- **THEN** 控制器 SHALL 允许 B 借用 A 闲置的 request 部分，使 B 的 eff_bps 提高但不超过 B 的 limit

#### Scenario: 多个 pod 按 request 加权瓜分
- **WHEN** 多个想要更多带宽的 pod 同时竞争同一份可借用带宽
- **THEN** 控制器 SHALL 按各 pod 的 request 比例分配借用份额，使 request 大的 pod 借到更多，best-effort pod 以小权重获得非零份额

#### Scenario: request pod 恢复发送时快速收回借出带宽
- **WHEN** 之前未用满 request 的 pod A 实际速率回升、需要其 request，而其闲置 request 已被 B 借走
- **THEN** 控制器 SHALL 在一个有界的硬上界周期数（N，可配，建议 1–2）内降低借用方 B 的 eff_bps 完成收回，使 A 重新获得至多其 request 的带宽，违约窗口不超过 N 个周期

#### Scenario: eff_bps 不超过自身 limit
- **WHEN** 控制器为任意 pod 计算 eff_bps
```

Full source: openspec/changes/edt-bandwidth-request-guarantee/specs/egress-bandwidth-request/spec.md

