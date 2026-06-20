// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package bwmap

import (
	"context"
	"iter"

	"github.com/cilium/statedb"
	"github.com/cilium/statedb/reconciler"

	"github.com/cilium/cilium/pkg/bpf"
)

// throttleOps 包装通用的 bpf MapOps，重写 Update 以保护 cilium_throttle map
// 中由数据面拥有的字段。
//
// 背景：通用 MapOps.Update 通过 BinaryValue 全量覆盖整条 56 字节 value，而
// edtInfoFromEdt 每次现造的 EdtInfo 里 TimeLast 与 SentBytes 都是 0。数据面
// 会持续累加 SentBytes、推进 TimeLast(EDT 起整形)，控制器每周期(默认 200ms)
// 写回 EffBps 都会触发一次 reconcile —— 若全量覆盖，就会把数据面正在维护的
// SentBytes/TimeLast 清零，破坏控制器自己的速率与积压观测。
//
// 因此 Update 改为 read-modify-write：先读 map 现值，保留数据面拥有的
// TimeLast 与 SentBytes，只覆盖控制面拥有的字段（Bps/EffBps/Request/Prio/
// TimeHorizonDrop），再写回。
type throttleOps struct {
	inner reconciler.Operations[Edt]
	m     throttleMap
}

func newThrottleOps(m throttleMap) reconciler.Operations[Edt] {
	return &throttleOps{
		inner: bpf.NewMapOps[Edt](m.Map),
		m:     m,
	}
}

func (o *throttleOps) Update(ctx context.Context, txn statedb.ReadTxn, rev statedb.Revision, entry Edt) error {
	// 读现值，保留数据面拥有的 TimeLast / SentBytes。
	key := &EdtId{Id: uint64(entry.EndpointID)}
	if cur, err := o.m.Lookup(key); err == nil {
		if info, ok := cur.(*EdtInfo); ok {
			entry = entry.withDatapathFields(info.TimeLast, info.SentBytes)
		}
	}
	// map 中尚无该 entry（首次写入）时 Lookup 失败，按 entry 自身的零值写入即可。
	return o.inner.Update(ctx, txn, rev, entry)
}

func (o *throttleOps) Delete(ctx context.Context, txn statedb.ReadTxn, rev statedb.Revision, entry Edt) error {
	return o.inner.Delete(ctx, txn, rev, entry)
}

func (o *throttleOps) Prune(ctx context.Context, txn statedb.ReadTxn, objs iter.Seq2[Edt, statedb.Revision]) error {
	return o.inner.Prune(ctx, txn, objs)
}
