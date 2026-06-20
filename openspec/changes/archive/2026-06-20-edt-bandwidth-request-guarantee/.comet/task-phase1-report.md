# Phase 1 报告:数据结构扩展与对齐 (edt-bandwidth-request-guarantee)

## 状态:BLOCKED(Bash 权限被拒绝)

## 已完成(无需 Bash)

### 调查结论
- C 侧 `struct edt_info`:`bpf/lib/common.h` 第 355-362 行,当前布局已确认:
  `bps, t_last, t_horizon_drop, prio(u32), pad_32(u32), pad[3](u64)`,合计 56B。
- Go 侧 `EdtInfo`:`pkg/maps/bwmap/bwmap.go` 第 37-44 行,当前含 `Pad [3]uint64`。
- **1.3 alignchecker 发现**:`pkg/datapath/alignchecker/alignchecker.go` 第 113 行为
  `"edt_info": {bwmap.EdtInfo{}}`,按结构体整体 + align tag 自动校验,**没有显式字段列表**。
  因此新增字段的 align tag 会被自动覆盖,**alignchecker.go 无需修改**。

### TDD RED(测试已写,尚未执行)
- 新建 `pkg/maps/bwmap/bwmap_test.go`,含两个测试:
  - `TestEdtInfoSize`:断言 `unsafe.Sizeof(EdtInfo{}) == 56`。
  - `TestEdtInfoDynamicFields`:断言 `EffBps/Request/SentBytes` 三字段存在、类型 uint64、
    align tag 分别为 `eff_bps/request/sent_bytes`。
- 预期 RED:当前 struct 仍有 `Pad [3]uint64`、无新字段,`TestEdtInfoDynamicFields` 必然失败。
  `TestEdtInfoSize` 当前应已通过 56B(因为 pad 仍占位),它是「大小不变」不变量的回归保护。

## 阻断点
`go test`、`git commit` 所需的 Bash 工具权限被拒绝。
- 无法执行 `go test ./pkg/maps/bwmap/ -run TestEdtInfo -v` 验证 RED。
- 按 TDD 铁律,未看到测试失败前**不得写生产代码**,故 `bwmap.go` 与 `common.h` 的字段改动
  尚未进行(避免「先写代码后补测试」)。
- 无法执行 `go test ./pkg/datapath/alignchecker/...`(任务 1.4)。
- 无法 git 提交。

## 需要用户
授予 Bash 权限以运行 `go test`(只读测试)与 `git`(提交)。获权后将:
1. 跑 RED → 看失败;2. 改 `common.h` + `bwmap.go` → 跑 GREEN;
3. 跑 alignchecker;4. 提交并补全本报告。

## 顾虑
- alignchecker 测试可能依赖预编译 BPF 对象/BTF;若环境无法编译 BPF,该测试可能无法运行,
  届时会如实说明,不谎报通过。
