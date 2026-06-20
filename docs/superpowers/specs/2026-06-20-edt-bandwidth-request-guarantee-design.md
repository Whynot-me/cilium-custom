---
comet_change: edt-bandwidth-request-guarantee
role: technical-design
canonical_spec: openspec
archived-with: 2026-06-20-edt-bandwidth-request-guarantee
status: final
---

# EDT 带宽 Request 保证与动态借用 — 技术设计

## Context

Cilium 1.17 的 BPF 带宽管理只支持 egress *limit*：每 pod 一个固定 `bps`，数据面 `bpf/lib/edt.h:edt_sched_departure` 用它算每包 earliest-departure-time 做整形。控制面 `pkg/datapath/linux/bandwidth` 把 limit 写入 statedb `Table[Edt]`（`pkg/maps/bwmap/table.go`），reconciler 同步到 BPF map `cilium_throttle`（key `edt_id`，value `edt_info`）。

本设计在不破坏 limit 行为的前提下，新增 egress *request*（最小保证）语义与动态借用/收回算法：紧张时保 request，空闲时最大化利用，数周期收敛。

关键现状（已核对源码）：
- `struct edt_info`（`bpf/lib/common.h:355`）有 `__u32 pad_32 + __u64 pad[3]` 约 28B 保留空间，可复用而不改 map entry 大小；Go `EdtInfo`（`pkg/maps/bwmap/bwmap.go:37`）经 `pkg/datapath/alignchecker` 与 C 强制对齐。
- `edt_info.t_last` 已存在：数据面被限速时把包推到未来，`t_last` 超过 now，是天然的「积压/被限速」信号。
- `Device`（`pkg/datapath/tables/device.go:90`）**无 Speed 字段**——只有 MTU/Flags/Selected/Type。

## Goals / Non-Goals

**Goals:**
- 新增 request 保证 + HTB 式动态借用/收回，输出每 pod `eff_bps ∈ [下界, limit]`。
- 控制器周期（100ms–1s 可配）观测实际速率、判定需求、计算并写回 eff_bps。
- 数据面按 eff_bps 整形，eff_bps==0 回退 bps 保兼容；维护 sent_bytes 计数。
- best-effort 防饿死；冷启动快、争用稳；保 request 快速收回。

**Non-Goals:**
- 调度器准入（Σrequest ≤ C），假定外部保证。
- ingress 方向、BBR 算法本身、XDP 路径。

## Decisions

### D1. 需求判定：EDT 积压为主 + 饱和率为辅
- 主：采样时 `t_last − now > backlog_thresh`（可配）⇒ 正被 eff_bps 限速 ⇒ 想要更多。复用已有 `t_last`，零新增字段，积压幅度反映想要程度。
- 辅：`a_i ≥ β·e_i`（β~0.9 可配）二次确认，覆盖采样落在空闲瞬间的边界。
- 只有「想要更多」的 pod 参与 borrow_pool 瓜分；满足型不分。
- 备选（仅饱和率 / 新增节流计数器）被否：前者漏突发，后者太粗太晚。

### D2. 分配模型：HTB 式借用池
- `borrow_pool = (C − Σrequest) + Σ idle_request_i`，`idle_request_i = max(0, r_i − a_i)`。
- 想要更多的 pod **按 request 加权**瓜分 pool；best-effort（request=0）用小非零借用权重避免零分。
- `e_target_i = 下界_i + 份额_i`，封顶 `l_i`，下界 = `r_i`（best-effort 为地板份额）。
- 备选（AIMD / max-min 水位填充）被否：前者公平性难证，后者不区分「想要 vs 满足」。

### D3. best-effort 防饿死：全局百分比地板
- 预留 `C × floor%`（可配，建议默认 ~5%）给所有 best-effort pod，地板内按小权重分。
- request pod 可抢占 best-effort 超出地板的部分；地板是硬下界。

### D4. 收敛：四象限非对称步长
| 场景 | 速度 |
|------|------|
| 给 + 池子充裕（冷启动/空闲） | 快 α_up→1 |
| 给 + 从在用者抢 | 慢 α |
| 收回保 request（A 醒来要回） | 硬上界 N 周期快速收回 |
| 收回再平衡 | 慢 α |

- 一般：`e_i += α·(e_target_i − e_i)`。振荡风险只在「给+争用」象限；空闲快给、保 request 快收都安全。
- 这修正了早期「收回一律慢调」的错误——保 request 的收回必须有硬周期上界，否则违约窗口不可控。

### D5. 写回路径：statedb reconciler
- `Table[Edt]` 新增 `EffBps` 字段，控制器每周期更新，现有 reconciler 同步到 map。与 limit 写入路径统一。
- 备选（控制器直接更新 map）被否：绕过 reconciler 一致性模型。

### D6. 节点带宽 C：sysfs link speed × 系数
- C = S × k，k∈(0,1] 可配（agent flag），(1−k)×S 留给 host。
- 设备由 Devices table 选定（`Selected=true`），S 从 sysfs `/sys/class/net/<name>/speed`（Mbps）读。
- 拿不到速率（虚拟/绑定口返回 -1 或报错）⇒ 退回纯 limit 行为 + 告警。
- 多出口设备：S 取选中设备速率之和（首版策略，可后续细化）。

### D7. 数据面字段与兼容
- edt_info 复用 pad 新增 `eff_bps`、`request`、`sent_bytes`。
- `edt_sched_departure`：`info->eff_bps > 0 ? eff_bps : bps`；每包累加 sent_bytes。
- **eff_bps=0 不变量（关键正确性）**：控制器一旦接管某 pod，每周期必须写正 eff_bps（≥地板，best-effort 也为正）；eff_bps=0 严格只表示「未托管」才回退 bps。否则 best-effort 的 bps=limit=C 会被误回退成不限速、吃满全节点。

### D8. 边界规则
- 多 pod 同时醒来 / Σeff_bps 短暂 > C：HTB 天花板故意超订，靠保 request 快速收回把违约窗口压到 ≤N 周期。
- 新建 pod 无历史 a_i：首周期 `eff_bps = max(request, 地板)`，之后冷启动快升。
- 亚秒突发：采样只读瞬时 t_last，建议默认短周期（100–250ms）。

## Risks / Trade-offs

- [借用/归还振荡] → 四象限步长：争用慢调，空闲/保 request 快。
- [best-effort 饿死] → 全局百分比地板硬下界。
- [eff_bps 误回退致 best-effort 不限速] → 管理 pod eff_bps 恒正不变量（D7）。
- [链路速率探测不可靠/虚拟网卡] → sysfs 拿不到退回纯 limit + 告警。
- [BPF 计数器回绕/entry 重建] → 控制器对计数回退视为不可用，不产生负速率。
- [Σeff_bps 超订致瞬时超发] → 保 request 收回硬上界 N 周期；调度器准入（外部）保证 Σrequest≤C。
- [Go↔C 结构不同步] → alignchecker 强制校验，新增字段同步改 Go/C。

## Migration Plan

- 字段以 pad 复用新增，map 大小不变，旧 entry 平滑读取。
- 未配 request 的 pod、未启用 C（探测失败/未配 flag）时保持纯 limit 行为。
- 回滚：控制器不写 eff_bps（保持未托管）即自动退回现有 limit。

## Test Strategy

- 控制器算法单测：需求判定（积压/饱和率）、借用按 request 加权瓜分、保 request 收回（≤N 周期）、best-effort 抢占+地板、四象限收敛（冷启动快升、争用不振荡）。
- 边界单测：计数器回绕/重置、新建 pod 首周期初值、eff_bps 恒正不变量（best-effort 不被误回退）。
- C 探测：sysfs speed 解析、多设备求和、探测失败退回纯 limit。
- 兼容性：未配 request 的 pod 与未启用 C 时退回纯 limit。
- alignchecker 对齐；BPF + Go 构建与相关测试套件。

## Open Questions

- 各 flag 默认值（k、周期、floor%、α、α_up、N、backlog_thresh、β）的具体取值——build 阶段定默认并允许调优。
- 多出口设备 S 求和 vs 主设备的最终策略（首版用求和）。
