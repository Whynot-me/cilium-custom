# Implementation Tasks

## 1. R4：计数回退不误借闲置 request

- [x] 1.1 `controller_alloc.go`：`PodState` 增加 `RateUnavailable bool`；闲置 request 借出计算跳过 `RateUnavailable` 的 pod。先写失败测试再改。
- [x] 1.2 `controller_cycle.go`：`cycleInput` 增加 `rateValid`，`sampleRate` 返回 ok=false 时置 RateUnavailable=true 传入 PodState。

## 2. S3：探测失败日志退避

- [x] 2.1 `controller.go`：`bandwidthController` 增加 `probeOK` 状态；探测失败仅状态变化时 Warn，恢复时 Info；metric 仍每次计数。提取可测的状态判定逻辑并加单测。

## 3. 验证

- [x] 3.1 跑 `go test ./pkg/datapath/linux/bandwidth/ ./pkg/datapath/types/`、gofmt、go vet，确认全绿且无回归。
