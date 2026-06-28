---
change: borrow-pool-idle-hysteresis
design-doc: docs/superpowers/specs/2026-06-28-borrow-pool-idle-hysteresis-design.md
base-ref: 96028caaf50ea1b5fadca7b8aa9b3e6a44df990c
archived-with: 2026-06-28-borrow-pool-idle-hysteresis
---

# Borrow Pool Idle Hysteresis 实施计划

**目标：** 在 `AllocateEffBps` Step 2 中为每个 lender pod 的 idle 贡献增加迟滞判断，消除观测噪声导致的借用方 eff_bps 无意义波动。

**架构概要：** 在 `rateController` 中增加 per-lender `lastLentIdle map[uint16]uint64`，记录上周期的 idle 贡献值。Step 2 计算 candidate = Request − Observed，与 lastLentIdle 比较：差值小于 `IdleHysteresisBytes`（C × IdleHysteresisPct / 100）时保持上周期值不动；差值超过阈值时更新。`AllocParams` 通过引用传递 `LentIdle` map，使 `AllocateEffBps` 保持可测试性。`IdleHysteresisBytes=0`（默认值）走原逻辑，已有测试无需修改。

**技术栈：** Go, cilium/pkg/datapath/{types,linux/bandwidth}

## 全局约束

- `IdleHysteresisPct` 默认 4，范围 [0, 50]。0 关闭迟滞（原行为）。
- Flag 名称：`--bandwidth-idle-hysteresis-percent`
- `IdleHysteresisBytes = C × IdleHysteresisPct / 100`，在 controller.go 的 `reconcileCycle` 中计算。
- `lastLentIdle` 仅存内存，不持久化到 statedb。
- 通过 `rateController.forget(epID)` 清理，与 `prevBytes` 一致。
- 所有现有测试无需修改（通过 `IdleHysteresisBytes=0` 保持向后兼容）。

archived-with: 2026-06-28-borrow-pool-idle-hysteresis
---

### Task 1：配置项和 AllocParams 支持迟滞

**涉及文件：**
- 修改：`pkg/datapath/types/bandwidth.go` — BandwidthConfig、flags、校验、默认值
- 修改：`pkg/datapath/linux/bandwidth/controller_alloc.go` — AllocParams + PodState 新增字段
- 修改：`pkg/datapath/linux/bandwidth/controller.go` — reconcileCycle 中计算 IdleHysteresisBytes

- [x] **Step 1.1：IdleHysteresisPct 添加到 BandwidthConfig 并注册 flag**

  在 `pkg/datapath/types/bandwidth.go` 中：

  在已有 flag 常量后添加（约 35 行）：
  ```go
  IdleHysteresisPctFlag = "bandwidth-idle-hysteresis-percent"
  ```

  在 `BandwidthConfig` 结构体中添加字段（约 76 行）：
  ```go
  IdleHysteresisPct int
  ```

  在 `Flags()` 方法中注册 flag（约 90 行）：
  ```go
  flags.Int(IdleHysteresisPctFlag, def.IdleHysteresisPct, "Percent of node bandwidth for per-lender idle hysteresis (0=off, 0-50)")
  ```

  验证：`go build ./pkg/datapath/types/`

- [x] **Step 1.2：添加 IdleHysteresisPct 校验**

  在 `pkg/datapath/types/bandwidth.go` 的 `Validate()` 方法中（约 121 行）：
  ```go
  if c.IdleHysteresisPct < 0 || c.IdleHysteresisPct > 50 {
      return fmt.Errorf("--%s must be in [0,50], got %d", IdleHysteresisPctFlag, c.IdleHysteresisPct)
  }
  ```

  验证：`go test ./pkg/datapath/types/`

- [x] **Step 1.3：添加默认值**

  在 `DefaultBandwidthConfig` 中（约 137 行）：
  ```go
  IdleHysteresisPct: 4,
  ```

- [x] **Step 1.4：AllocParams 添加 IdleHysteresisBytes 和 LentIdle；PodState 添加 ID**

  在 `pkg/datapath/linux/bandwidth/controller_alloc.go`：

  `AllocParams` 添加（约 59 行）：
  ```go
  IdleHysteresisBytes uint64
  LentIdle            map[uint16]uint64
  ```

  `PodState` 添加（约 33 行）：
  ```go
  ID uint16
  ```

  验证：`go build ./pkg/datapath/linux/bandwidth/`

- [x] **Step 1.5：在 controller.go 中计算 IdleHysteresisBytes**

  在 `reconcileCycle` 的 `AllocParams` 构造处（163-171 行）：
  ```go
  params := AllocParams{
      Capacity:            capacity,
      BestEffortPct:       uint64(c.p.Config.BestEffortFloorPct),
      Alpha:               uint64(c.p.Config.ConvergeAlphaPct),
      AlphaUp:             uint64(c.p.Config.ConvergeAlphaUpPct),
      ReclaimCycles:       uint64(c.p.Config.ReclaimCycles),
      SaturatedPct:        uint64(c.p.Config.SaturatedPct),
      BacklogThreshN:      uint64(c.p.Config.BacklogThresholdNS),
      IdleHysteresisBytes: capacity * uint64(c.p.Config.IdleHysteresisPct) / 100,
      LentIdle:            c.rc.lastLentIdle,
  }
  ```

- [x] **Step 1.6：提交**

  ```bash
  git add pkg/datapath/types/bandwidth.go pkg/datapath/linux/bandwidth/controller_alloc.go pkg/datapath/linux/bandwidth/controller.go
  git commit -m "feat(bandwidth): add IdleHysteresisPct config and AllocParams fields"
  ```

archived-with: 2026-06-28-borrow-pool-idle-hysteresis
---

### Task 2：rateController 跨周期迟滞状态

**涉及文件：**
- 修改：`pkg/datapath/linux/bandwidth/controller_cycle.go`

- [x] **Step 2.1：rateController 增加 lastLentIdle 字段**

  ```go
  type rateController struct {
      prevBytes    map[uint16]uint64
      lastLentIdle map[uint16]uint64
  }
  ```

- [x] **Step 2.2：newRateController 初始化**

  ```go
  func newRateController() *rateController {
      return &rateController{
          prevBytes:    make(map[uint16]uint64),
          lastLentIdle: make(map[uint16]uint64),
      }
  }
  ```

- [x] **Step 2.3：forget 中清理**

  ```go
  func (c *rateController) forget(epID uint16) {
      delete(c.prevBytes, epID)
      delete(c.lastLentIdle, epID)
  }
  ```

- [x] **Step 2.4：runCycle 中设置 PodState.ID**

  在 `runCycle` 的 pod-building 循环中设置 `ID: in.epID`。

  验证：`go build ./pkg/datapath/linux/bandwidth/`

- [x] **Step 2.5：提交**

  ```bash
  git add pkg/datapath/linux/bandwidth/controller_cycle.go
  git commit -m "feat(bandwidth): add lastLentIdle to rateController with lifecycle"
  ```

archived-with: 2026-06-28-borrow-pool-idle-hysteresis
---

### Task 3：AllocateEffBps Step 2 迟滞算法

**涉及文件：**
- 修改：`pkg/datapath/linux/bandwidth/controller_alloc.go`

- [x] **Step 3.1：定位 Step 2 代码**

  现有代码（约 143-153 行）：
  ```go
  pool := int64(pr.Capacity) - int64(reserved)
  for _, p := range pods {
      if p.Request > 0 && !p.RateUnavailable && p.Observed < p.Request {
          pool += int64(p.Request - p.Observed)
      }
  }
  ```

- [x] **Step 3.2：替换为迟滞逻辑**

  ```go
  pool := int64(pr.Capacity) - int64(reserved)
  for _, p := range pods {
      if p.Request == 0 || p.RateUnavailable || p.Observed >= p.Request {
          continue
      }
      candidate := int64(p.Request - p.Observed)
      if pr.IdleHysteresisBytes == 0 || pr.LentIdle == nil {
          pool += candidate
          continue
      }
      last, hasLast := pr.LentIdle[p.ID]
      if !hasLast {
          pool += candidate
          pr.LentIdle[p.ID] = uint64(candidate)
      } else {
          diff := candidate - int64(last)
          if diff < 0 {
              diff = -diff
          }
          if uint64(diff) >= pr.IdleHysteresisBytes {
              pool += candidate
              pr.LentIdle[p.ID] = uint64(candidate)
          } else {
              pool += int64(last)
          }
      }
  }
  ```

- [x] **Step 3.3：运行现有测试确认无回归**

  ```bash
  go test ./pkg/datapath/linux/bandwidth/ -run 'TestAlloc_' -v -count=1
  ```

- [x] **Step 3.4：提交**

  ```bash
  git add pkg/datapath/linux/bandwidth/controller_alloc.go
  git commit -m "feat(bandwidth): add per-lender idle hysteresis in AllocateEffBps Step 2"
  ```

archived-with: 2026-06-28-borrow-pool-idle-hysteresis
---

### Task 4：测试

**涉及文件：**
- 修改：`pkg/datapath/linux/bandwidth/controller_alloc_test.go`

- [x] **Step 4.1：单 lender 阈值内波动，idle 贡献不变**

  ```go
  func TestIdleHysteresis_WithinThreshold(t *testing.T) {
      p := defaultAllocParams(1000)
      p.IdleHysteresisBytes = 40
      lentIdle := map[uint16]uint64{1: 200}
      p.LentIdle = lentIdle
      pods := []PodState{
          {ID: 1, Request: 500, Limit: 800, Observed: 280, BacklogNS: 0, CurrentEff: 500},
      }
      out := AllocateEffBps(pods, p)
      _ = out
      if lentIdle[1] != 200 {
          t.Fatalf("阈值内波动不应更新 lentIdle: got %d, want 200", lentIdle[1])
      }
  }
  ```

- [x] **Step 4.2：单 lender 跨阈值时更新**

  ```go
  func TestIdleHysteresis_CrossThreshold(t *testing.T) {
      p := defaultAllocParams(1000)
      p.IdleHysteresisBytes = 40
      lentIdle := map[uint16]uint64{1: 200}
      p.LentIdle = lentIdle
      pods := []PodState{
          {ID: 1, Request: 500, Limit: 800, Observed: 100, BacklogNS: 0, CurrentEff: 500},
      }
      AllocateEffBps(pods, p)
      if lentIdle[1] != 400 {
          t.Fatalf("跨阈值变化应更新 lentIdle: got %d, want 400", lentIdle[1])
      }
  }
  ```

- [x] **Step 4.3：多 lender 独立维护互不干扰**

  ```go
  func TestIdleHysteresis_MultiLender(t *testing.T) {
      p := defaultAllocParams(1000)
      p.IdleHysteresisBytes = 40
      lentIdle := map[uint16]uint64{1: 200, 2: 100}
      p.LentIdle = lentIdle
      pods := []PodState{
          {ID: 1, Request: 500, Limit: 800, Observed: 290, BacklogNS: 0, CurrentEff: 500},
          {ID: 2, Request: 500, Limit: 800, Observed: 300, BacklogNS: 0, CurrentEff: 500},
      }
      AllocateEffBps(pods, p)
      if lentIdle[1] != 200 {
          t.Fatalf("lender1 阈值内不应更新: got %d, want 200", lentIdle[1])
      }
      if lentIdle[2] != 200 {
          t.Fatalf("lender2 跨阈值应更新为 200: got %d, want 200", lentIdle[2])
      }
  }
  ```

- [x] **Step 4.4：forget 清理 lastLentIdle**

  ```go
  func TestIdleHysteresis_ForgetCleanup(t *testing.T) {
      ctrl := newRateController()
      ctrl.lastLentIdle[1] = 200
      ctrl.lastLentIdle[2] = 100
      ctrl.forget(1)
      if _, ok := ctrl.lastLentIdle[1]; ok {
          t.Errorf("forget(1) 后 lastLentIdle[1] 应被删除")
      }
      if v := ctrl.lastLentIdle[2]; v != 100 {
          t.Errorf("forget(1) 不影响其他 endpoint: lastLentIdle[2] = %d, want 100", v)
      }
  }
  ```

- [x] **Step 4.5：运行全部测试确认无回归**

  ```bash
  go test ./pkg/datapath/linux/bandwidth/ -v -count=1 2>&1 | tail -40
  ```

- [x] **Step 4.6：提交**

  ```bash
  git add pkg/datapath/linux/bandwidth/controller_alloc_test.go
  git commit -m "test(bandwidth): add 4 tests for per-lender idle hysteresis"
  ```
