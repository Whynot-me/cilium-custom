## Context

当前 `AllocateEffBps` Step 2 每周期直接使用 `Request − Observed` 作为 idle contribution 加入 pool。当 lender pod 的 Observed 在阈值内小幅波动时（如真实需求 350，但观测在 300~400 间抖动），idle contribution 随之起伏，导致借用方 B/C 的 target 被无意义地反复调整。

虽然 `convergeStep` 的慢步长（Alpha=50%）能衰减单周期跳变幅度，但当 lender 抖动频率接近控制周期时，跳变持续发生，步长只能缩幅不能消除。场景 4 (闲置借用) 的 pool 波动是正常行为，但场景 8 的"跨 request 边界阶跃"虽不在此次范围内，"连续小幅抖动"则是本次要解决的问题。

## Goals / Non-Goals

**Goals:**
- 消除 lender 单周期观测噪声导致的 B/C eff_bps 无意义波动
- 保持 O(1) 复杂度（不引入乘除法，不增加控制周期开销）
- 新增一个可配参数，现场可调
- 零容量浪费：稳态时全部 idle 正常出借

**Non-Goals:**
- 不解决跨 request 边界阶跃（架构 doc 场景 8，属于 EMA+去抖的范围）
- 不修改数据面 BPF
- 不修改 needReclaim 路径
- 不修改 convergeStep 四象限收敛逻辑
- 不处理新 pod 冷启动特例

## Decisions

### Decision 1: Pool 迟滞（Per-Lender lastLentIdle）而非静态系数或 EMA

| 方案 | 抑制抖动 | 稳态容量浪费 | 响应真实变化 | 复杂度 |
|:--|:--:|:--:|:--:|:--:|
| 静态系数 (×80%) | 仅缩幅 20% | 长期 20% 固定浪费 | 立即 | 1 行 |
| **Pool 迟滞（本 Design）** | ✅ 完全消除阈值内抖动 | **零** | 超阈值立即 | ~15 行 + 跨周期字段 |
| EMA 平滑 | ✅ 完全平滑 | 跟随滞后 | 半衰期 ~2 周期 | ~20 行 + 跨周期字段 |

Pool 迟滞在"最小改动"和"零容量浪费"两个维度上最优，且物理含义最清晰。

### Decision 2: 阈值以节点带宽百分比计算

以 `C × hysteresisPct / 100` 作为迟滞阈值，比绝对值 bytes/sec 更适应不同带宽节点：

- 100 MB/s 节点（低端设备）→ 4% = 4 MB/s
- 1000 MB/s 节点（标准 10Gbps）→ 4% = 40 MB/s
- 12500 MB/s 节点（100Gbps）→ 4% = 500 MB/s

默认 4%，可通过 `--bandwidth-idle-hysteresis-percent` flag 配置（范围 0~50）。

### Decision 3: 跨周期状态挂在 rateController 上

`rateController` 已有 `prevBytes map[uint16]uint64`，再加一个 `lastLentIdle map[uint16]uint64` 遵循相同模式：key=epID，按 endpoint 生命周期清理。新增状态不持久化到 statedb，仅在内存中随控制周期维护。

选择不持久化到 statedb 的原因：
- 不是关键状态：丢失后下周期 candidate 从 0 起步，首周期直接更新，行为等价于"无迟滞"一周期
- 避免 statedb 读/写锁开销
- rateController 已有的 prevBytes 也是内存状态，保持一致

## Risks / Trade-offs

- **[跟踪误差]** lender 真实需求在 |threshold| 内缓慢偏移时，pool 会锁定在上周期的 lastLentIdle。误差上界为 threshold bytes/sec，当真实偏移累积超过阈值后单周期追平。这是用"可接受的误差上限"换"零虚假波动"。
- **[起步行为]** 新 pod 或无历史状态的 lender 首周期 lastLentIdle=0，candidate 直接作为 lent 值写入，行为等价于当前"全额出借"。非特例处理。
- **[needReclaim 兼容]** needReclaim 触发时 borrower 一步归还，与 pool 计算路径无关，迟滞不影响。
- **[阈值粒度过大]** 若阈值设置超过 lender.request，少量闲置会因慢速漂移被延迟借出。默认 4% 远小于 request（通常 ≥ C×10%），安全。
