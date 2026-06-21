# Implementation Tasks

> 注意：backlog flag 默认值、request>limit 是否在注解层 clamp 等细节将在 `/comet-design` 的 brainstorming/Design Doc 中最终确定，本任务列表可能据此细化。

## 1. request 透传签名贯通

- [x] 1.1 `pkg/maps/bwmap/table.go`：`NewEdt` 签名新增 request 参数，写入 `Edt.Request`；同步全部调用方
- [x] 1.2 `pkg/datapath/types/bandwidth.go`：`BandwidthManager.UpdateBandwidthLimit` 接口签名新增 request 参数
- [x] 1.3 `pkg/datapath/linux/bandwidth/bandwidth.go`：`manager.UpdateBandwidthLimit` 实现同步新签名，`NewEdt` 调用传入 request（host endpoint 仍为 0）
- [x] 1.4 `pkg/datapath/fake/types/bandwidth.go`：fake 实现同步新签名
- [x] 1.5 `pkg/endpoint/policy.go`：`UpdateBandwidthPolicy` 签名新增 request 参数，透传给 `EndpointPolicyBandwidthEvent`
- [x] 1.6 `pkg/endpoint/events.go`：`EndpointPolicyBandwidthEvent` 解析 request 注解值并传入 `UpdateBandwidthLimit`

## 2. request 注解读取与解析

- [x] 2.1 `pkg/endpoint/endpoint.go`：从 `pod.Annotations[bandwidth.EgressBandwidthRequest]` 读取并传入 `UpdateBandwidthPolicy`
- [x] 2.2 `pkg/k8s/watchers/pod.go`：读取 request 注解传入 `UpdateBandwidthPolicy`，并把 request 注解纳入 `annoChangedBandwidth` 变更检测
- [x] 2.3 request 注解值解析复用 `GetBytesPerSec`；解析失败按现有 limit 失败方式降级（记录、不 panic）

## 3. backlog 阈值可配 flag

- [x] 3.1 `pkg/datapath/types/bandwidth.go`：新增 `BacklogThresholdNS` 配置项 + flag 定义 + 默认值 + `Validate()` 范围校验
- [x] 3.2 `pkg/datapath/linux/bandwidth/controller.go`：用 `Config.BacklogThresholdNS` 替换硬编码的 `BacklogThreshN: 0`

## 4. 测试与验证

- [x] 4.1 单测：request 注解解析（合法值、非法值降级、缺失为 0）
- [x] 4.2 单测：`Edt.Request` 经 `NewEdt`/`UpdateBandwidthLimit` 正确落入 `cilium_throttle` entry（request 非 0）；仅配 limit 时 Request=0 行为同 best-effort
- [x] 4.3 单测：backlog flag 解析与范围校验；controller 使用配置值判定 `wantsMore`
- [x] 4.4 全量构建 `go build ./...`，跑 `pkg/datapath/linux/bandwidth`、`pkg/maps/bwmap`、`pkg/endpoint`、`pkg/datapath/types`、`pkg/k8s/watchers` 相关测试套件，确认全绿无回归
