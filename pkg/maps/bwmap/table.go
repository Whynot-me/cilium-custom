// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package bwmap

import (
	"encoding"
	"strconv"

	"github.com/cilium/statedb"
	"github.com/cilium/statedb/index"
	"github.com/cilium/statedb/reconciler"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/cilium/cilium/pkg/bpf"
)

const EdtTableName = "bandwidth-edts"

// Edt is defines the "earliest departure time" pacing for a specific
// Cilium endpoint. This structure is stored in Table[Edt] and reconciled
// to the cilium_throttle BPF map.
//
// Edt is stored by value as it's relatively tiny.
type Edt struct {
	// EndpointID is the identity of the endpoint being throttled.
	EndpointID uint16

	// BytesPerSecond is the bandwidth limit for the endpoint.
	BytesPerSecond uint64

	// Request 是该 endpoint 的最小保证速率（bytes/sec），0 表示 best-effort。
	Request uint64

	// EffBps 是节点带宽控制器写回的有效天花板（bytes/sec）。为 0 表示该
	// entry 未被控制器接管，数据面回退到 BytesPerSecond（兼容原有 limit 行为）。
	EffBps uint64

	Prio uint32

	// TimeHorizonDrop is the maximum allowed departure time nanoseconds
	// delta in future.
	TimeHorizonDrop uint64

	// Status is the BPF map reconciliation status of this throttle entry.
	Status reconciler.Status

	// tLast 与 sentBytes 是数据面拥有的字段（EDT 起整形时间戳、累计发送字节）。
	// 控制面不产生它们；reconcile 写回时由 throttleOps 从 map 现值读出并回填，
	// 以免全量覆盖把数据面正在维护的这两个字段清零。不导出，仅包内流转。
	tLast     uint64
	sentBytes uint64
}

// withDatapathFields 返回带上数据面拥有字段（t_last/sent_bytes）的副本，
// 供 reconcile 写回时保留这两个字段。
func (e Edt) withDatapathFields(tLast, sentBytes uint64) Edt {
	e.tLast = tLast
	e.sentBytes = sentBytes
	return e
}

var EdtIDIndex = statedb.Index[Edt, uint16]{
	Name: "endpoint-id",
	FromObject: func(t Edt) index.KeySet {
		return index.NewKeySet(index.Uint16(t.EndpointID))
	},
	FromKey:    index.Uint16,
	FromString: index.Uint16String,
	Unique:     true,
}

func NewEdt(endpointID uint16, bytesPerSecond uint64, request uint64, prio uint32) Edt {
	return Edt{
		EndpointID:      endpointID,
		BytesPerSecond:  bytesPerSecond,
		Request:         request,
		Prio:            prio,
		TimeHorizonDrop: uint64(DefaultDropHorizon),
		Status:          reconciler.StatusPending(),
	}
}

func NewEdtTable() (statedb.RWTable[Edt], error) {
	return statedb.NewTable(
		EdtTableName,
		EdtIDIndex,
	)
}

func (e Edt) BinaryKey() encoding.BinaryMarshaler {
	k := EdtId{uint64(e.EndpointID)}
	return bpf.StructBinaryMarshaler{Target: &k}
}

func (e Edt) BinaryValue() encoding.BinaryMarshaler {
	v := edtInfoFromEdt(e)
	return bpf.StructBinaryMarshaler{Target: &v}
}

// edtInfoFromEdt 把 statedb 的 Edt 映射为写入 cilium_throttle map 的 EdtInfo。
// Request 与 EffBps 是 request 特性新增的动态字段，必须一并带入，否则控制器
// 写回的有效速率无法到达数据面。
func edtInfoFromEdt(e Edt) EdtInfo {
	return EdtInfo{
		Bps:             e.BytesPerSecond,
		TimeLast:        e.tLast, // 数据面拥有，reconcile 时由 throttleOps 回填保留
		TimeHorizonDrop: e.TimeHorizonDrop,
		Prio:            e.Prio,
		EffBps:          e.EffBps,
		Request:         e.Request,
		SentBytes:       e.sentBytes, // 数据面拥有，同上
	}
}

func (e Edt) TableHeader() []string {
	return []string{
		"EndpointID",
		"BitsPerSecond",
		"Prio",
		"TimeHorizonDrop",
		"Status",
	}
}

func (e Edt) TableRow() []string {
	// Show the limit as bits per second as that's how it is configured via
	// the annotation.
	quantity := resource.NewQuantity(int64(e.BytesPerSecond*8), resource.DecimalSI)
	return []string{
		strconv.FormatUint(uint64(e.EndpointID), 10),
		quantity.String(),
		strconv.FormatUint(uint64(e.Prio), 10),
		strconv.FormatUint(e.TimeHorizonDrop, 10),
		e.Status.String(),
	}
}
