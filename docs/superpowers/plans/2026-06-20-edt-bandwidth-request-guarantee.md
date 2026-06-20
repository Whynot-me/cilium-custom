---
comet_change: edt-bandwidth-request-guarantee
role: implementation-plan
canonical_spec: openspec
base_ref: 0db95967f554c95ee21a1fb7268bb5785e563d9d
design_doc: docs/superpowers/specs/2026-06-20-edt-bandwidth-request-guarantee-design.md
archived-with: 2026-06-20-edt-bandwidth-request-guarantee
---

# EDT 带宽 Request 保证与动态借用 — 实现计划

> 本计划由 Design Doc（同名 specs 目录）与 `openspec/changes/edt-bandwidth-request-guarantee/tasks.md` 推导而来，
> 所有源码锚点已对照当前 base_ref 核实。计划按依赖顺序分阶段，每个 task 完成后 tasks.md 打勾 + 单独 commit。

## 源码锚点（已核实）

- `bpf/lib/common.h:355` `struct edt_info`，保留空间 `pad_32`（L360）+ `pad[3]`（L361），共 28B 可复用。
- `pkg/maps/bwmap/bwmap.go:37` `type EdtInfo`：`Bps`(L38) / `TimeLast align:"t_last"`(L39) / `Pad32 align:"pad_32"`(L42) / `Pad [3]uint64 align:"pad"`(L43)。
- `bpf/lib/edt.h:44` `edt_sched_departure`：L63 `if (!info->bps)`、L70 用 `info->bps` 算 delay、L71/L83 读写 `info->t_last`。
- `pkg/maps/bwmap/table.go:25` `type Edt`（statedb 值），`NewEdt`(L52)、`NewEdtTable`(L62)、`BinaryKey/BinaryValue`(L69+)。
- `pkg/datapath/linux/bandwidth/`：`bandwidth.go` / `cell.go` / `ops.go`(reconciler) / `ops_test.go`。

## 不变量（贯穿全程，每个 task 都要守住）

- **map entry 大小不变**：新增字段只能吃 `pad_32`+`pad[3]` 的 28B。新增 `eff_bps`(u64)+`request`(u64)+`sent_bytes`(u64)=24B ≤ 28B；剩 4B 仍留 pad。
- **eff_bps==0 == 未托管**（D7 关键正确性）：控制器一旦接管某 pod，每周期必写正 `eff_bps`（best-effort 也 ≥ 地板，恒正）。数据面 `eff_bps>0 ? eff_bps : bps`，0 严格只表示「未托管回退 bps」。
- **Go↔C 对齐**：任何字段增改同步 C struct + Go struct + alignchecker，并跑对齐测试。
- **兼容回退**：未配 request / C 探测失败 / 未启 flag ⇒ 行为与现有纯 limit 完全一致。

archived-with: 2026-06-20-edt-bandwidth-request-guarantee
---

## 阶段 1 — 数据结构扩展与对齐（tasks 1.1–1.4）

依赖：无（地基）。先做，因为后续数据面/控制器都依赖新字段。

- [x] **1.1** `bpf/lib/common.h` `struct edt_info`：在 `pad_32`/`pad[3]` 区域新增 `__u64 eff_bps; __u64 request; __u64 sent_bytes;`，保留至少一个 pad 占位维持总大小。字段顺序与 Go 严格对应。
- [x] **1.2** `pkg/maps/bwmap/bwmap.go` `EdtInfo`：新增 `EffBps uint64 align:"eff_bps"`、`Request uint64 align:"request"`、`SentBytes uint64 align:"sent_bytes"`，缩减 `Pad` 数组到剩余大小。
- [x] **1.3** `pkg/datapath/alignchecker`：注册/更新 `edt_info` 对齐期望（若该处显式列结构体），确保新字段被覆盖。
- [x] **1.4** 跑 alignchecker 测试（`go test ./pkg/datapath/alignchecker/...`）确认 Go↔C 对齐通过。

验收：alignchecker 测试绿；map value 大小未变（可在测试中断言 `unsafe.Sizeof`）。

## 阶段 2 — 数据面整形与计数（tasks 2.1–2.3）

依赖：阶段 1（字段就位）。

- [x] **2.1** `bpf/lib/edt.h` `edt_sched_departure`：引入 `__u64 rate = info->eff_bps > 0 ? info->eff_bps : info->bps;`；将 L63 的 `if (!info->bps)` 早退与 L70 的 delay 计算改用 `rate`。`rate==0` 仍早退（未限速）。
- [x] **2.2** 放行包路径累加 `sent_bytes`：用 `ctx_wire_len(ctx)` 有效长度 `__sync_fetch_and_add` 或 `WRITE_ONCE(info->sent_bytes, ...+len)`（与现有 t_last 写法一致的并发模型）。
- [x] **2.3** 兼容性核对：未配 request 的 pod（`eff_bps==0`）走 `bps` 分支，行为与改动前逐字节一致。

验收：BPF 编译通过；构造 `eff_bps==0` 与 `eff_bps>0` 两路 delay 计算正确；`sent_bytes` 单调累加。

## 阶段 3 — 配置入口（tasks 3.1–3.4）

依赖：阶段 1（`Edt`/`EdtInfo` 字段）。可与阶段 2 并行。

- [x] **3.1** egress request 注解：定义新注解 key 与解析（沿用现有 egress-bandwidth 注解作为 limit），落到 endpoint→bandwidth 路径。
- [x] **3.2** 节点可分配带宽 C：新增 agent flag（系数 `k∈(0,1]`）；从选中设备（Devices table `Selected=true`）读 sysfs `/sys/class/net/<name>/speed`（Mbps→bps），多设备求和，`C = S×k`。探测失败（-1/错误）⇒ 退回纯 limit + 告警日志。
- [x] **3.3** 新增 flag：控制周期 `period`（100ms–1s，校验范围）、best-effort 地板百分比 `floor%`、收敛参数（`α`、`α_up`、`N`、`backlog_thresh`、`β`）的默认值与解析（Open Question 默认值在此定）。
- [x] **3.4** `Table[Edt]` 新增 `EffBps`/`Request` 字段（`table.go`），request 经 `UpdateBandwidthPolicy`/`UpdateBandwidthLimit` 写入；调整 `NewEdt`、`BinaryValue` 映射到 `EdtInfo`。

验收：flag 解析与边界校验单测；`Edt`→`EdtInfo` 序列化把 request/eff_bps 正确带入 map value。

## 阶段 4 — 节点带宽控制器（tasks 4.1–4.6，核心）

依赖：阶段 1、3。最复杂，算法集中于此。

- [x] **4.1** `pkg/datapath/linux/bandwidth` 新增控制器 cell + ticker（按 `period`），通过 `cell.go` 注入；启动条件：C 探测成功且有托管 pod，否则空转/不接管。
- [x] **4.2** 每周期读全量 `sent_bytes`，与上周期差值 / Δt 算每 pod 实际速率 `a_i`；计数回退（entry 重建/回绕）视为本周期不可用，不产生负速率。
- [x] **4.3** 需求判定（D1）：主 `t_last − now > backlog_thresh`，辅 `a_i ≥ β·e_i`。分配（D2）：`borrow_pool = (C−Σrequest)+Σ max(0,r_i−a_i)`，想要更多的 pod 按 request 加权瓜分，`e_target_i = 下界_i + 份额_i` 封顶 `l_i`。
- [x] **4.4** best-effort 防饿死（D3）：预留 `C×floor%` 地板，best-effort 用小非零权重；request pod 可抢占地板以上部分，地板为硬下界。守住 eff_bps 恒正不变量。
- [x] **4.5** 收敛（D4 四象限非对称步长）：给+池充裕→`α_up`快升；给+争用→慢`α`；保 request 收回→硬上界 `N` 周期；再平衡→慢`α`。
- [x] **4.6** 写回（D5）：每周期把 `eff_bps` 写入 `Table[Edt].EffBps`，复用现有 statedb reconciler（`ops.go`）同步到 `cilium_throttle` map。不绕过 reconciler。

验收：见阶段 5 单测；本地起 agent 不 panic，无托管 pod 时不写 eff_bps（保持回退）。

## 阶段 5 — 测试与验证（tasks 5.1–5.4）

依赖：阶段 1–4。

- [x] **5.1** 控制器算法单测：需求判定（积压/饱和率）、按 request 加权瓜分、保 request 收回 ≤N 周期、best-effort 抢占+地板、四象限收敛（冷启动快升、争用不振荡）。
- [x] **5.2** 边界单测：`sent_bytes` 回绕/重置不产负速率；新建 pod 首周期 `eff_bps=max(request,地板)`；eff_bps 恒正（best-effort 不被误回退成不限速）。
- [x] **5.3** 兼容性测试：未配 request 的 pod 与未启 C 时退回纯 limit；C 探测失败路径告警 + 回退。
- [x] **5.4** 全量构建：BPF（`make -C bpf` 或对应 target）+ Go，跑 `pkg/maps/bwmap`、`pkg/datapath/linux/bandwidth`、`pkg/datapath/alignchecker` 测试套件，确认全绿。

验收：上述测试全部通过；alignchecker 通过；无回归。

archived-with: 2026-06-20-edt-bandwidth-request-guarantee
---

## 执行顺序与提交

1 → (2 ‖ 3) → 4 → 5。阶段 1 必须最先（地基）；2、3 可并行；4 依赖 1+3；5 收口。
每个 task 验收后：tasks.md 对应行打勾 + 独立 git commit（不积攒）。遇构建/测试失败先加载 `systematic-debugging`，根因定位前不改源码。

## 风险对照（来自 Design Risks）

- 借用振荡 → 4.5 四象限步长。
- best-effort 饿死 → 4.4 硬地板 + eff_bps 恒正。
- 速率探测不可靠 → 3.2 退回纯 limit + 告警。
- 计数回绕 → 4.2 回退视为不可用。
- 超订瞬时超发 → 4.5 保 request 硬上界 N 周期。
- Go↔C 不同步 → 1.3/1.4 alignchecker 强校验。
