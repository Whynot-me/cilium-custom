## MODIFIED Requirements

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
