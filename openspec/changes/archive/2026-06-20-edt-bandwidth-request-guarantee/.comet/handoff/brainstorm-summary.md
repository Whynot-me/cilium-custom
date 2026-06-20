# Brainstorm Summary

- Change: edt-bandwidth-request-guarantee
- Date: 2026-06-20

## 确认的技术方案

### 整体架构
在现有 EDT egress limit 基础上增加 request 保证 + 动态借用/收回。控制面新增周期性「节点带宽控制器」，数据面扩展 edt_info。

### 核心算法（已确认）
- **需求判定（如何分辨 pod 想要更多带宽）**：以 **EDT 积压为主判据，饱和率为辅助**。
  - 主判据：采样时 `t_last − now > backlog_thresh`（可配，默认接近 0/一个周期量级）→ 该 pod 正在被 eff_bps 限速、想要更多。复用 edt_info 已有 `t_last` 字段，零新增字段；积压幅度还可反映「想要多少」。
  - 辅助：`a_i ≥ β·e_i`（β~0.9 可配）做二次确认，覆盖采样落在空闲瞬间、t_last≈now 但实际想要更多的边界。
  - 互补反馈：给了带宽后若 a_i 不涨且积压消失，下周期 EMA 自动回收。
  - 「想要更多」的 pod 才参与 borrow_pool 瓜分；满足型 pod（不积压、未饱和）不分。
- **分配模型：HTB 式借用池**。每周期重算：
  - `borrow_pool = (C − Σrequest) + Σ idle_request`，其中 `idle_request_i = max(0, r_i − a_i)`（a_i = 观测速率）。
  - 饱和（a_i 接近 e_i）且想要更多的 pod 瓜分 borrow_pool。
  - 每 pod 目标 `e_target_i = 保底_i + 分得份额_i`，封顶于 limit l_i，下界为 request r_i（best-effort 为地板）。
- **借用公平：按 request 加权**瓜分 borrow_pool。best-effort（request=0）用一个小的非零借用权重，避免零分。
- **best-effort 防饥死：全局百分比地板**。预留 C 的可配百分比（默认待定，建议 ~5%）给所有 best-effort pod，在该地板内按（小）权重分配；request pod 可抢占 best-effort 超出地板的部分。
- **收敛：四象限非对称步长**（修正了早期「收回一律慢调」的错误）：

  | 场景 | 速度 | 理由 |
  |------|------|------|
  | 给 + 池子充裕（冷启动/空闲） | 快（α_up→1） | 不与人争，无振荡风险 |
  | 给 + 需从在用者手里抢 | 慢（小 α） | 防抢占振荡 |
  | **收回保 request（A 醒来要回闲置 request）** | **硬上界 N 周期（1–2，可配）快速收回** | request 是底线，违约窗口必须有界 |
  | 收回做再平衡（借用方需求降/best-effort 间洗牌） | 慢（小 α） | 平滑防振荡 |

  - 一般步长：`e_i += α·(e_target_i − e_i)`，α∈(0,1] 可配。
  - 关键洞察：振荡风险只在「给+争用」象限；空闲快给、保 request 快收都安全。
  - 边界覆盖：request pod 醒来立即可用 request（永久下界）+ 快升到借用上限；best-effort pod 空闲节点上靠快升迅速拿份额。

### 写回路径（已确认）
走现有 statedb `Table[Edt]` + reconciler：新增 `EffBps` 字段，控制器每周期更新 Table，reconciler 同步到 cilium_throttle map。与 limit 写入路径一致，状态统一。

### 节点带宽 C 探测（已确认 + 设计发现）
- C = S × k，k∈(0,1] 可配系数（agent flag），为 host 流量预留 (1−k)×S。
- **设计发现**：`pkg/datapath/tables/device.go` 的 `Device` 结构体**没有 Speed 字段**（只有 MTU/Flags/Selected/Type 等）。因此：
  - 用 Devices table 选出 egress 设备（`Selected=true`）。
  - 链路速率 S 从 sysfs `/sys/class/net/<name>/speed`（Mbps）读取。
  - 虚拟设备/绑定口拿不到速率（返回 -1 或报错）→ 退回纯 limit 行为并告警。

### 数据面（已确认）
- edt_info 复用 pad 空间新增：`eff_bps`、`request`、`sent_bytes`（累计字节）。
- `edt_sched_departure`：eff_bps>0 用 eff_bps，否则回退 bps（兼容）。
- 每包累加 sent_bytes；控制器读相邻周期差值算 a_i，含计数回退（重置/重建）防御。
- map entry 大小不变，alignchecker 校验 Go↔C 对齐。

### 边界与正确性约束（本轮确认）
1. **多 pod 同时醒来 / Σeff_bps 短暂 > C**：HTB 天花板是故意超订（借用语义本就如此）；实际超发由「保 request 快速收回（≤N 周期）」把违约窗口压到有界。
2. **request pod 之间争用**：request 永为下界、永不被借走，互不饿死；超发部分按 request 加权分 borrow_pool，无需额外优先级层。
3. **新建 pod 无历史 a_i**：第一周期 `eff_bps = max(request, 地板份额)`（request pod 立即拿保证，best-effort 拿地板），之后冷启动快升。保守、无瞬时超订。
4. **亚秒突发**：控制器采样时只读瞬时 `t_last`；建议默认用较短周期（100–250ms）降低突发被平均的概率。不新增高水位字段（YAGNI）。
5. **eff_bps=0 语义陷阱（关键正确性）**：best-effort 的 `bps=limit=C`（不限速），若误回退 bps 会吃满全节点。约束：**控制器一旦接管某 pod，每周期必须写正的 eff_bps（≥地板，best-effort 也为正）**；`eff_bps=0` 严格只表示「未托管」（控制器未启用/遗留 entry）才回退 bps。数据面逻辑不变（`eff_bps>0?eff_bps:bps`），靠控制器侧不变量 managed⇒eff_bps>0 保证正确。推论：控制器要管 best-effort 就必须给它写 eff_bps，不能放任跑 bps。

### 配置项
- pod request：新注解（沿用 egress-bandwidth 作 limit）。
- 节点 flag：带宽系数 k、控制周期（100ms–1s，建议默认短周期）、best-effort 地板百分比、EMA α（慢调步长）、α_up（快升步长）、backlog_thresh（积压阈值）、β（饱和率阈值）、N（保 request 收回上界周期数）。

## 关键取舍与风险

- [借用/归还振荡] → EMA 比例步长有界收敛，天然防抖。
- [best-effort 饿死] → 全局百分比地板下界保护。
- [链路速率探测不可靠/虚拟网卡] → sysfs speed 拿不到时退回纯 limit + 告警。
- [BPF 计数器回绕/entry 重建] → 控制器对计数回退做防御，速率视为不可用而非负值。
- [Go↔C 结构不同步] → alignchecker 强制校验。
- [多出口网卡] → S 取选中设备总和或主设备（Design Doc 细化）。

## 测试策略

- 控制器算法单元测试：借用、按 request 加权瓜分、归还、best-effort 抢占+地板、EMA 收敛（数周期内到位、不振荡）。
- 计数器回绕/重置边界测试。
- C 探测测试：sysfs speed 解析、探测失败退回纯 limit。
- 兼容性测试：未配 request 的 pod 与未启用 C 时退回纯 limit 行为。
- alignchecker 对齐测试；BPF + Go 构建与相关测试套件。

## Spec Patch

待定：当前 delta spec 的「节点带宽 C 自动探测」场景描述为「探测网卡链路速率」，需补充/明确：
- 链路速率来源为 sysfs `/sys/class/net/<dev>/speed`，设备由 Devices table 选定。
- **新增「需求判定」验收场景**：controller 以 EDT 积压（t_last − now）为主、饱和率（a_i/e_i）为辅判定 pod 是否「想要更多带宽」；只有想要更多的 pod 参与 borrow_pool 瓜分。当前 spec 的借用场景隐含「想要更多」但未定义判据，需补一条。
- 借用公平按 request 加权、EMA 收敛、全局百分比地板这三条算法约束，delta spec 已有对应需求（动态借用、防饿死、收敛），措辞基本覆盖；如需可补一条「按 request 加权」的验收场景。
- **新增「冷启动/空闲快升」验收场景**：之前空闲的 pod 醒来想发，且节点有空闲带宽时，eff_bps 应在 1–2 周期内快速拉升到目标（非对称收敛）；当前 spec 的收敛需求只说「数周期收敛」，未区分空闲快升 vs 争用慢调，需补一条边界场景。
