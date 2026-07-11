# QoS Request 功能验证参考文档

## 概述

本文档用于验证 Cilium Bandwidth Manager 的 QoS Request 扩展功能是否正常工作。分两个层面：

1. **控制器层面** — 验证 bandwidth controller 周期分配循环正常运行，eff_bps 正确计算
2. **BPF 数据面层面** — 验证 throttle map 中各 endpoint 的 eff_bps 写入正确

---

## 一、QoS Request 控制器状态检查

### 1.1 查看带宽管理器启用状态

```bash
kubectl exec -n kube-system cilium-<pod-suffix> -- cilium status | grep Bandwidth
```

**预期输出：**

```
BandwidthManager: EDT with BPF [CUBIC] [<物理网卡>, Meta]
```

**说明：** 表示 EDT 带宽管理已启用，FQ qdisc 已挂载到物理网卡。如果只显示 `BandwidthManager: EDT` 而没有 `[CUBIC] [<dev>, Meta]`，说明带宽管理未完全初始化。

### 1.2 查看控制器 Prometheus 指标

```bash
kubectl exec -n kube-system cilium-<pod-suffix> -- cilium-dbg metrics list | grep bandwidth_request
```

**预期输出（5 个指标）：**

```
cilium_bandwidth_request_cycle_errors_total           0
cilium_bandwidth_request_eff_bps_writes_total         N      ← 持续增长
cilium_bandwidth_request_managed_pods                 M      ← 当前管理的 endpoint 数
cilium_bandwidth_request_node_capacity_bytes          X      ← 节点可分配带宽(bytes/sec)
cilium_bandwidth_request_probe_failures_total          0
```

**指标解读：**

| 指标 | 健康值 | 异常值及排查方向 |
|------|--------|------------------|
| `cycle_errors_total` | 持续为 0 | > 0 → 检查 controller 日志 `kubectl logs -n kube-system cilium-<pod> \| grep "bandwidth-controller"` |
| `eff_bps_writes_total` | 持续递增 | 不增长 → controller 循环可能卡住，检查是否开启了 `enable-bandwidth-request: true` |
| `managed_pods` | 等于该节点非 host endpoint 数 | 远小于 endpoint 总数 → 确认 has-bw-config C 程序是否覆盖了所有带注解的 Pod |
| `node_capacity_bytes` | 应接近链路速率 × node-bandwidth-fraction | 值异常（如 10Gbps 默认值但实际是无线网卡）→ 需手动设置 `bandwidth-node-capacity-bytes` |
| `probe_failures_total` | 持续为 0 | > 0 → 设备探测失败，检查 `/sys/class/net/<dev>/speed` 是否可读 |

### 1.3 查看控制器运行日志

```bash
kubectl logs -n kube-system cilium-<pod-suffix> --tail=100 2>&1 | grep -E 'bandwidth-controller|bandwidth controller'
```

**预期日志片段：**

```
level=info msg="bandwidth controller: cycle start"          subsys=bandwidth-controller
level=info msg="bandwidth controller: cycle done (N managed)" subsys=bandwidth-controller
level=info msg="Setting qdisc qdisc=fq device=<物理网卡>"     subsys=bandwidth-controller
```

### 1.4 ConfigMap 配置确认

```bash
kubectl get configmap -n kube-system cilium-config -o yaml | grep -A 1 -E 'bandwidth|bw'
```

**关键配置项：**

```yaml
enable-bandwidth-manager: "true"
enable-bandwidth-request: "true"        # QoS Request 功能开关
bandwidth-node-capacity-bytes: "..."    # 节点容量覆盖（无线网卡需手动设置）
node-bandwidth-fraction: "0.9"          # 可用带宽比例
best-effort-floor-percent: "5"          # best-effort 防饿死保底比例
bandwidth-control-period-ms: "200"      # 分配周期
bandwidth-backlog-threshold-ns: "1000000"
```

---

## 二、BPF 数据面验证

### 2.1 查看 throttle BPF map

```bash
kubectl exec -n kube-system cilium-<pod-suffix> -- bpftool map dump name cilium_throttle
```

**输出格式（EdtInfo 结构体，56 bytes/entry）：**

```
key: XX XX 00 00 00 00 00 00    ← 8 字节，endpoint ID（小端序）
value:
AA AA AA AA AA AA AA AA    ← offset 0-7:   bps         — 静态限速(bytes/sec)
BB BB BB BB BB BB BB BB    ← offset 8-15:  t_last      — 上次发送时间戳
CC CC CC CC CC CC CC CC    ← offset 16-23: t_horizon_drop — 丢弃阈值(默认2s)
DD DD DD DD                ← offset 24-27: prio        — 优先级
00 00 00 00                ← offset 28-31: padding
EE EE EE EE EE EE EE EE    ← offset 32-39: eff_bps     — 控制器分配的有效速率 ★
FF FF FF FF FF FF FF FF    ← offset 40-47: request     — Pod 注解请求值 ★
GG GG GG GG GG GG GG GG    ← offset 48-55: sent_bytes  — 累计发送字节 ★
```

**重点关注字段：**

- `eff_bps`（offset 32-39）— 控制器分配的有效速率，0 表示未受控制器管理（回退到 bps）
- `request`（offset 40-47）— Pod 注解 `bandwidth.cilium.io/egress-request` 的值，0 表示 best-effort
- `sent_bytes`（offset 48-55）— 累计发送字节数，用于控制器观测实际发送速率

### 2.2 自动解析脚本

```bash
kubectl exec -n kube-system cilium-<pod-suffix> -- bpftool map dump name cilium_throttle 2>&1 | python3 -c "
import sys, struct, re
data = sys.stdin.read()
blocks = data.split('key:')
for block in blocks[1:]:
    lines = block.strip().split('\n')
    key_bytes = bytes([int(b,16) for b in lines[0].strip().split()])
    key = struct.unpack('<Q', key_bytes)[0]
    val_hex = []
    for l in lines[1:]:
        l = l.strip()
        if l == 'value:' or not l: continue
        for w in l.split():
            if re.match(r'^[0-9a-fA-F]{2}$', w): val_hex.append(w)
    if len(val_hex) < 56: continue
    vb = bytes([int(b,16) for b in val_hex])
    bps  = struct.unpack('<Q', vb[0:8])[0]
    eff  = struct.unpack('<Q', vb[32:40])[0]
    req  = struct.unpack('<Q', vb[40:48])[0]
    sent = struct.unpack('<Q', vb[48:56])[0]
    # B/s → Mb/s: ÷125000 (1 byte=8bits, 1Mb=1e6bits)
    to_mbps = lambda v: v * 8 / 1_000_000
    print(f'ep={key:>6}  limit={to_mbps(bps):>7.2f}Mb/s  request={to_mbps(req):>7.2f}Mb/s  eff_bps={to_mbps(eff):>7.2f}Mb/s  sent_bytes={sent}')
"
```

### 2.3 分配结果判定标准

| Pod 类型 | 预期 eff_bps | 说明 |
|----------|-------------|------|
| 有 request 注解 | ≈ request 值 | request 在容量范围内时全额保障 |
| 只有 limit 注解 | best-effort floor | 从保底池分配，不参与 request-weighted 分配 |
| 无带宽注解 | best-effort floor | 同上 |
| request > 剩余容量 | 按 request-weighted 比例收缩 | 所有 request Pod 按比例缩小 |

**计算参考：**

```
best-effort floor per pod = node_capacity × BestEffortFloorPct ÷ 100 ÷ best_effort_pod_count
```

### 2.4 借还机制验证

创建和删除带不同 request 值的 Pod，观察 eff_bps 的重新分配：

| 操作 | 预期控制器行为 |
|------|---------------|
| 新增高 request Pod | 现有 Pod 的 eff_bps 按比例收缩 |
| 删除高 request Pod | 其余 Pod 按 request-weighted 重新瓜分释放的带宽 |
| 新增 best-effort Pod | best-effort floor 被进一步均分，request Pod 不受影响 |
| request 总和 < 链路容量 | 每个 Pod 得到全额 request，余量 idle |

---

## 三、快速健康检查清单

```bash
# 一行命令快速验证
echo "=== 1. Bandwidth status ===" && \
kubectl exec -n kube-system cilium-<pod> -- cilium status | grep Bandwidth && \
echo "" && \
echo "=== 2. Controller metrics ===" && \
kubectl exec -n kube-system cilium-<pod> -- cilium-dbg metrics list | grep bandwidth_request && \
echo "" && \
echo "=== 3. Throttle map entries ===" && \
kubectl exec -n kube-system cilium-<pod> -- bpftool map dump name cilium_throttle | grep -c "key:" && \
echo "entries found"
```

**健康标准：**

- [ ] `cilium status` 显示 `BandwidthManager: EDT with BPF` 且包含物理网卡名
- [ ] `cycle_errors_total` = 0
- [ ] `probe_failures_total` = 0
- [ ] `managed_pods` > 0 且与节点 endpoint 数匹配
- [ ] 每个有 request 注解的 Pod 在 BPF map 中 `eff_bps` ≈ `request`
- [ ] 无带宽注解的 Pod 在 BPF map 中 `eff_bps` > 0（best-effort floor 防饿死）

---

## 四、已知限制

| 场景 | 说明 |
|------|------|
| **同节点 pod-to-pod** | EDT 不生效。流量经 `ipv4_local_delivery()` 直接 bpf_redirect，不走 FQ qdisc |
| **无线网卡 sysfs speed** | WiFi 设备通常不上报 `/sys/class/net/<dev>/speed`，节点容量需手动设置 |
| **仅限 egress 方向** | EDT 只对 Pod 出站流量生效，入站不受限 |
