# egress-bandwidth-request Specification

## Purpose
TBD - created by archiving change edt-bandwidth-request-guarantee. Update Purpose after archive.
## Requirements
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
系统 SHALL 在每个控制周期为每个受管 pod 计算一个有效天花板 eff_bps，并满足：eff_bps 始终位于 [request, limit] 区间内（best-effort pod 的下界为防饿死保底值而非 0）。计算 SHALL 优先将节点的空闲带宽（C 减去所有 pod 已用量）分配给有超发需求的 pod，且任何 pod 的 eff_bps 不得超过其自身 limit。多个想要更多带宽的 pod 之间 SHALL 按各自 request 加权瓜分可借用带宽（best-effort 以一个小的非零权重参与）。当一个 request pod 的实际速率低于其 request 时，其闲置配额的借出量 SHALL 应用迟滞平滑：相邻周期借出量的变化不超过可配阈值时保持借出量不变。

#### Scenario: 从全局余量借用
- **WHEN** pod B 的实际速率接近其当前 eff_bps 且存在未被任何 pod 使用的带宽（C − Σ实际用量 > 0）
- **THEN** 控制器 SHALL 提高 B 的 eff_bps，优先消耗全局余量，但不超过 B 的 limit

#### Scenario: 借用未达 request 的 pod 的闲置配额（迟滞平滑）
- **WHEN** 全局余量不足，且存在配置了 request 的 pod A 实际速率低于其 request（有闲置保证配额），同时 pod B 想要更多带宽
- **THEN** 控制器 SHALL 计算 A 的 candidate idle（Request − Observed），将该值与前一周期的实际借出量比较；若差值绝对值小于可配迟滞阈值，SHALL 保持借出量不变；若差值达到或超过阈值，SHALL 更新借出量并差额计入 pool，允许 B 借用

#### Scenario: 多个 pod 按 request 加权瓜分
- **WHEN** 多个想要更多带宽的 pod 同时竞争同一份可借用带宽
- **THEN** 控制器 SHALL 按各 pod 的 request 比例分配借用份额，使 request 大的 pod 借到更多，best-effort pod 以小权重获得非零份额

#### Scenario: request pod 恢复发送时快速收回借出带宽
- **WHEN** 之前未用满 request 的 pod A 实际速率回升、需要其 request，而其闲置 request 已被 B 借走
- **THEN** 控制器 SHALL 在一个有界的硬上界周期数（N，可配，建议 1–2）内降低借用方 B 的 eff_bps 完成收回，使 A 重新获得至多其 request 的带宽，违约窗口不超过 N 个周期；迟滞机制不阻碍收回路径——A 的实际速率大幅回升时 candidate idle 变化必然超过阈值，单周期释放

#### Scenario: eff_bps 不超过自身 limit
- **WHEN** 控制器为任意 pod 计算 eff_bps
- **THEN** 计算结果 SHALL 不超过该 pod 的 limit，也 SHALL 不低于该 pod 的 request（best-effort 为保底值）

### Requirement: best-effort 带宽抢占与防饿死
系统 SHALL 允许配置了 request 的 pod 在需要时抢占 best-effort（request=0）pod 占用的带宽，但 SHALL 为 best-effort pod 保留一个大于 0 的最小保底带宽，使其不被完全饿死。

#### Scenario: request pod 抢占 best-effort 带宽
- **WHEN** 配置了 request 的 pod 需要更多带宽而节点带宽紧张，且 best-effort pod 正占用带宽
- **THEN** 控制器 SHALL 降低 best-effort pod 的 eff_bps 以让出带宽给 request pod

#### Scenario: best-effort 保留最小保底
- **WHEN** 带宽被 request pod 全面抢占
- **THEN** 每个 best-effort pod 的 eff_bps SHALL 不低于配置的最小保底值（大于 0）

### Requirement: 收敛性
系统 SHALL 使每个 pod 的 eff_bps 在带宽需求变化后于数个控制周期内收敛到目标分配，避免在相邻周期间剧烈振荡。收敛 SHALL 是非对称的：在节点有充足空闲带宽时对有需求的 pod 快速提升 eff_bps；在需要从正在使用带宽的其他 pod 处收回以再平衡时平滑调整。

#### Scenario: 需求变化后数个周期内收敛
- **WHEN** 某 pod 的带宽需求发生阶跃变化
- **THEN** 控制器 SHALL 在数个（有界个数）周期内将相关 pod 的 eff_bps 调整到位，而非单周期突变或持续振荡

#### Scenario: 冷启动 / 空闲快升
- **WHEN** 一个之前空闲的 pod 醒来想要发送，且此时节点存在充足空闲带宽（borrow_pool 充裕）
- **THEN** 控制器 SHALL 在 1–2 个周期内快速将该 pod 的 eff_bps 提升到目标，而非用慢步长逐周期爬升

#### Scenario: 争用时平滑调整
- **WHEN** 提升某 pod 的 eff_bps 需要从正在使用带宽的其他 pod 处收回（再平衡，非保 request）
- **THEN** 控制器 SHALL 使用小步长平滑调整，避免抢占振荡

### Requirement: 数据面按 eff_bps 整形并保持兼容
数据面 SHALL 按控制器写回的 eff_bps 对 pod egress 流量做 earliest-departure-time 整形；当 eff_bps 为 0（控制器未接管该 entry）时，数据面 SHALL 回退到使用原有 bps 字段，使未被控制器管理的既有 pod 行为保持不变。数据面 SHALL 在每次转发时累加该 pod 的发送字节计数器。控制器一旦接管某 pod，SHALL 在每个周期为其写入一个严格大于 0 的 eff_bps（best-effort pod 至少为其地板份额），使 eff_bps==0 严格仅表示「未被控制器接管」。

#### Scenario: 控制器已写回 eff_bps
- **WHEN** 数据面处理一个 pod 的 egress 包且该 pod 的 edt_info.eff_bps 大于 0
- **THEN** 数据面 SHALL 使用 eff_bps 计算包的 departure time 进行整形

#### Scenario: eff_bps 未设置时回退 bps（兼容性）
- **WHEN** 数据面处理一个 pod 的 egress 包且该 pod 的 edt_info.eff_bps 为 0
- **THEN** 数据面 SHALL 使用原有 bps 字段整形，行为与现有 egress limit 完全一致

#### Scenario: 受管 best-effort pod 不被误回退为不限速
- **WHEN** 控制器接管了一个 best-effort pod（其 bps=limit=C，回退会导致不限速）
- **THEN** 控制器 SHALL 每周期为其写入大于 0 的 eff_bps（至少为地板份额），使数据面始终按 eff_bps 整形而不回退到 bps

#### Scenario: 累加发送字节
- **WHEN** 数据面放行一个受管 pod 的 egress 包
- **THEN** 数据面 SHALL 将该包的有效长度累加到该 pod 的 sent_bytes 计数器

#### Scenario: map 布局兼容
- **WHEN** edt_info 结构体被扩展以容纳新字段
- **THEN** 扩展 SHALL 复用现有保留（pad）空间，使 BPF map 的 entry 大小与 max_entries 不变，旧 entry 可被平滑读取

