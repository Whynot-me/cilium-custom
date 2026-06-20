# SDD Progress — edt-bandwidth-request-guarantee

base-ref: 0db95967f554c95ee21a1fb7268bb5785e563d9d
branch: feature/20260620/edt-bandwidth-request-guarantee
review_mode: thorough | tdd_mode: tdd | build_mode: subagent-driven-development

## Phases (plan checkboxes)
- [x] Phase 1 (1.1-1.4): edt_info 字段扩展 + Go EdtInfo + alignchecker
- [x] Phase 2 (2.1-2.3): 数据面 eff_bps 整形 + sent_bytes 计数 + 兼容
- [ ] Phase 3 (3.1-3.4): 配置入口 (request 注解, C 探测 flag, 收敛 flag, Table[Edt])
- [ ] Phase 4 (4.1-4.6): 节点带宽控制器 (观测/需求判定/借用/防饿死/收敛/写回)
- [ ] Phase 5 (5.1-5.4): 测试与全量构建

## Log

Task Phase1: complete (commit 818099e, RED TestEdtInfoDynamicFields fail -> GREEN pass; alignchecker PASS vs compiled bpf_alignchecker.o; size 56B unchanged)
Task Phase2: complete (commit ac7faa2; bpf/tests/edt_test.c RED 3 fails -> GREEN 3 pass via BPF_PROG_RUN; bpf_lxc.o+bpf_host.o build clean -Werror)
Task Phase2 review: Critical fixed (drop path), commit 4892698; 4/4 bpf subtests PASS; datapath build clean.
Phase 4 CORE (alloc algorithm): commits ef4a950 (impl, 12 tests) + 5e449e6 (review fixes). 
  Opus review found 3 real bugs (C1 uint64 overflow >34Gbps, I1 geometric reclaim never completing, I2 hasSurplus misclassifying contention) — all FIXED + regression tests (13 tests total). 
  REMAINING Phase 4 wiring: 4.1 ticker cell, 4.2 sent_bytes->rate sampling, 4.6 write EffBps to Table[Edt]+reconciler. 
  REMAINING Phase 3: request annotation, C sysfs probe, flags, Table[Edt] EffBps/Request fields. 
  REMAINING Phase 5: integration tests + full build.
Phase 3 (3.1-3.4) DONE: commit fad3ac7. Edt Request/EffBps fields, BandwidthConfig flags+Validate, capacity.go sysfs probe, EgressBandwidthRequest annotation.
Phase 4 partial DONE: commits ef4a950+5e449e6 (alloc algo), 60c2a92 (sampling+cycle). Tasks 4.2-4.5 done. Tests cover 5.1-5.3.
REMAINING: 4.1 ticker cell (live), 4.6 map writeback (live statedb wiring), 5.4 full build.
Phase 4 wiring (4.1/4.6) DONE: commit 2f0a60a — registerController job.Timer, reconcileCycle (probe C / dump map / read Edt / runCycle / write EffBps back). daemon builds.
Phase 5 (5.4) DONE: Go suites + alignchecker (real obj) + BPF bpf_lxc/host/overlay -Werror + edt BPF_PROG_RUN all green.
ALL 5 PHASES COMPLETE. tasks.md fully checked.
