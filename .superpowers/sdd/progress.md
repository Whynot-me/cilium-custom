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
