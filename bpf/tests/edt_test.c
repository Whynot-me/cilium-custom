// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
/* Copyright Authors of Cilium */

/* Unit tests for edt_sched_departure() pacing in bpf/lib/edt.h.
 *
 * Covers the egress-bandwidth-request datapath behaviour:
 *  - eff_bps takes precedence over bps when non-zero
 *  - eff_bps == 0 falls back to bps (compatibility with the static limit)
 *  - sent_bytes is accumulated by the wire length of forwarded packets
 */

#include "common.h"

#include "bpf/ctx/skb.h"
#include "pktgen.h"

/* Enable the bandwidth manager code path in edt.h. THROTTLE_MAP and
 * THROTTLE_MAP_SIZE are provided by node_config.h.
 */
#define ENABLE_BANDWIDTH_MANAGER

/* Mock ktime_get_ns() so departure-time math is deterministic. */
#define KTIME_FIXED_NS 1000000000ULL /* 1s */
#define ktime_get_ns mock_ktime_get_ns
static __u64 mock_ktime_now = KTIME_FIXED_NS;
static __always_inline __u64 mock_ktime_get_ns(void)
{
	return mock_ktime_now;
}

#include "node_config.h"
#include "lib/edt.h"

#define WIRE_LEN 1500

/* Build a minimal IPv4/TCP packet and set the EDT aggregate so that
 * edt_sched_departure() looks up our throttle entry.
 */
static __always_inline int build_pkt(struct __ctx_buff *ctx, __u64 aggregate)
{
	struct pktgen builder;
	struct tcphdr *l4;

	pktgen__init(&builder, ctx);
	l4 = pktgen__push_ipv4_tcp_packet(&builder,
					  (__u8 *)mac_one, (__u8 *)mac_two,
					  v4_pod_one, v4_pod_two,
					  tcp_src_one, tcp_svc_one);
	if (!l4)
		return -1;
	pktgen__finish(&builder);

	edt_set_aggregate(ctx, (__u32)aggregate);
	return 0;
}

static __always_inline void put_throttle(__u64 id, __u64 bps, __u64 eff_bps)
{
	struct edt_id k = { .id = id };
	struct edt_info v = {
		.bps = bps,
		.eff_bps = eff_bps,
		.t_horizon_drop = 2000000000ULL,
		.t_last = 0,
		.sent_bytes = 0,
	};
	map_update_elem(&THROTTLE_MAP, &k, &v, BPF_ANY);
}

CHECK("tc", "edt_eff_bps_used_when_set")
int test_eff_bps_used_when_set(struct __ctx_buff *ctx)
{
	test_init();

	TEST("eff_bps used when set", {
		struct edt_id k = { .id = 1 };
		struct edt_info *info;
		__u64 first_t_last;

		mock_ktime_now = KTIME_FIXED_NS;
		/* bps very high, eff_bps low: pacing must use eff_bps. With
		 * eff_bps=125000 B/s a ~1500B frame has delay ~12ms; the high
		 * bps would yield ~1.5us. Two back-to-back packets let us
		 * observe the per-packet advance and confirm it matches eff_bps.
		 */
		put_throttle(1, 1000000000ULL, 125000ULL);

		/* First packet: tstamp==now, so t_last is set to now. */
		build_pkt(ctx, 1);
		ctx->tstamp = KTIME_FIXED_NS;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info);
		first_t_last = info->t_last;
		assert(first_t_last == KTIME_FIXED_NS);

		/* Second packet at the same now: t_next = t_last + delay must
		 * push t_last forward by the eff_bps-derived delay (~12ms),
		 * far more than the high-bps delay (~1.5us).
		 */
		build_pkt(ctx, 1);
		ctx->tstamp = KTIME_FIXED_NS;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info);
		/* delay = wire_len * 1e9 / 125000 ~= 12ms for a ~1500B frame.
		 * Require >= 10ms so the high static bps (~1.5us) cannot satisfy
		 * it: this proves eff_bps, not bps, drove the pacing.
		 */
		assert(info->t_last >= first_t_last + 10000000ULL);
	});

	test_finish();
}

CHECK("tc", "edt_bps_fallback")
int test_bps_fallback(struct __ctx_buff *ctx)
{
	test_init();

	TEST("eff_bps and bps fallback pace identically", {
		struct edt_id k = { .id = 2 };
		struct edt_info *info1;
		struct edt_info *info2;
		__u64 t_last_eff;
		__u64 t_last_bps;

		/* Entry A: only eff_bps set. Entry B: only bps, same rate value.
		 * Both must produce the same departure time, proving the bps
		 * fallback path matches the eff_bps path bit for bit.
		 */
		mock_ktime_now = KTIME_FIXED_NS;
		put_throttle(2, 0, 125000ULL); /* eff_bps only */
		build_pkt(ctx, 2);
		ctx->tstamp = 0;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info1 = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info1);
		t_last_eff = info1->t_last;

		mock_ktime_now = KTIME_FIXED_NS;
		put_throttle(2, 125000ULL, 0); /* bps only (fallback) */
		build_pkt(ctx, 2);
		ctx->tstamp = 0;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info2 = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info2);
		t_last_bps = info2->t_last;

		assert(t_last_eff == t_last_bps);
	});

	test_finish();
}

CHECK("tc", "edt_sent_bytes_accumulates")
int test_sent_bytes_accumulates(struct __ctx_buff *ctx)
{
	test_init();

	TEST("sent_bytes accumulates by wire length on forward", {
		struct edt_id k = { .id = 3 };
		struct edt_info *info;
		__u64 after_one;
		__u64 after_two;

		/* rate==0 (eff_bps==0 && bps==0): unmanaged, packet forwarded
		 * unshaped, so each packet still counts exactly once.
		 */
		put_throttle(3, 0, 0);
		build_pkt(ctx, 3);
		ctx->tstamp = 0;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info);
		after_one = info->sent_bytes;
		assert(after_one > 0);

		build_pkt(ctx, 3);
		ctx->tstamp = 0;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info);
		after_two = info->sent_bytes;
		/* Exactly one packet's worth added per forwarded packet. */
		assert(after_two == after_one * 2);
	});

	test_finish();
}

CHECK("tc", "edt_drop_not_counted")
int test_drop_not_counted(struct __ctx_buff *ctx)
{
	test_init();

	TEST("dropped packet does not count sent_bytes", {
		struct edt_id k = { .id = 4 };
		struct edt_info *info;
		__u64 counted;

		/* First packet primes t_last to now via the early branch
		 * (t_next <= now), so it is forwarded and counted. Then shrink
		 * the horizon so the next packet's stacked delay is dropped.
		 */
		mock_ktime_now = KTIME_FIXED_NS;
		put_throttle(4, 0, 10000ULL); /* eff_bps 10000 B/s */
		build_pkt(ctx, 4);
		ctx->tstamp = KTIME_FIXED_NS;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_OK);
		info = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info);
		assert(info->t_last == KTIME_FIXED_NS); /* early branch primed t_last */
		counted = info->sent_bytes;
		assert(counted > 0);

		/* Tighten the horizon to 1us. The next packet's delay (>=100us
		 * for a ~1500B frame at 10000 B/s) exceeds it -> CTX_ACT_DROP.
		 */
		info->t_horizon_drop = 1000ULL;
		build_pkt(ctx, 4);
		ctx->tstamp = KTIME_FIXED_NS;
		assert(edt_sched_departure(ctx, bpf_htons(ETH_P_IP)) == CTX_ACT_DROP);
		info = map_lookup_elem(&THROTTLE_MAP, &k);
		assert(info);
		/* The dropped packet must not have been counted. */
		assert(info->sent_bytes == counted);
	});

	test_finish();
}
