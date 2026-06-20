// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package bwmap

import (
	"context"
	"testing"

	"github.com/cilium/ebpf/rlimit"
	"github.com/stretchr/testify/require"

	"github.com/cilium/cilium/pkg/bpf"
	"github.com/cilium/cilium/pkg/testutils"
)

// TestPrivilegedThrottleOpsPreservesDatapathFields 是 C2 的集成回归测试：
// 控制器每周期通过 reconcile 写回 eff_bps 时，绝不能清零数据面正在维护的
// sent_bytes 与 t_last。该 bug 在纯函数单测里抓不到，必须用真实 map 往返。
func TestPrivilegedThrottleOpsPreservesDatapathFields(t *testing.T) {
	testutils.PrivilegedTest(t)
	bpf.CheckOrMountFS("")
	require.NoError(t, rlimit.RemoveMemlock())

	m := throttleMap{ThrottleMap()}
	require.NoError(t, m.OpenOrCreate())
	t.Cleanup(func() { _ = m.Unpin(); _ = m.Close() })

	const epID = uint16(42)
	key := &EdtId{Id: uint64(epID)}

	// 1. 模拟数据面：写入一条带有 sent_bytes 与 t_last 的 entry。
	require.NoError(t, m.Update(key, &EdtInfo{
		Bps:       1000,
		TimeLast:  123456789,
		SentBytes: 999999,
	}))

	// 2. 控制器写回 eff_bps：经 throttleOps.Update（read-modify-write）。
	ops := newThrottleOps(m)
	e := NewEdt(epID, 1000, 0, 0)
	e.EffBps = 700
	e.Request = 300
	require.NoError(t, ops.Update(context.Background(), nil, 0, e))

	// 3. 读回：eff_bps/request 被更新，sent_bytes/t_last 必须保留。
	got, err := m.Lookup(key)
	require.NoError(t, err)
	info := got.(*EdtInfo)

	require.Equal(t, uint64(700), info.EffBps, "EffBps 应被写回")
	require.Equal(t, uint64(300), info.Request, "Request 应被写回")
	require.Equal(t, uint64(999999), info.SentBytes, "SentBytes 必须保留，不能被清零")
	require.Equal(t, uint64(123456789), info.TimeLast, "TimeLast 必须保留，不能被清零")
}
