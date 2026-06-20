// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package bwmap

import (
	"reflect"
	"testing"
	"unsafe"
)

// TestEdtInfoSize ensures the cilium_throttle map value stays binary
// compatible with the BPF-side struct edt_info: adding the dynamic
// bandwidth fields must reuse the existing reserved (pad) space so the
// map entry total size never changes.
func TestEdtInfoSize(t *testing.T) {
	const want = 56
	if got := unsafe.Sizeof(EdtInfo{}); got != want {
		t.Fatalf("unsafe.Sizeof(EdtInfo{}) = %d, want %d", got, want)
	}
}

// TestEdtInfoDynamicFields ensures the dynamic bandwidth control fields
// exist with the expected names, types and align tags so they line up
// with the BPF-side struct edt_info.
func TestEdtInfoDynamicFields(t *testing.T) {
	typ := reflect.TypeOf(EdtInfo{})

	want := []struct {
		name      string
		alignTag  string
		fieldType reflect.Kind
		offset    uintptr
	}{
		{"EffBps", "eff_bps", reflect.Uint64, 32},
		{"Request", "request", reflect.Uint64, 40},
		{"SentBytes", "sent_bytes", reflect.Uint64, 48},
	}

	for _, w := range want {
		f, ok := typ.FieldByName(w.name)
		if !ok {
			t.Errorf("EdtInfo is missing field %q", w.name)
			continue
		}
		if f.Type.Kind() != w.fieldType {
			t.Errorf("EdtInfo.%s kind = %s, want %s", w.name, f.Type.Kind(), w.fieldType)
		}
		if got := f.Tag.Get("align"); got != w.alignTag {
			t.Errorf("EdtInfo.%s align tag = %q, want %q", w.name, got, w.alignTag)
		}
		// Offset must match the BPF-side struct edt_info layout exactly, so
		// that name+size checks alone cannot mask a misplaced field.
		if f.Offset != w.offset {
			t.Errorf("EdtInfo.%s offset = %d, want %d", w.name, f.Offset, w.offset)
		}
	}
}

// TestNewEdtSetsRequest 验证 NewEdt 把 request 参数写入 Edt.Request，并能
// 随 edtInfoFromEdt 映射进 EdtInfo.Request，使控制器拿到真实 request。
func TestNewEdtSetsRequest(t *testing.T) {
	e := NewEdt(7, 1000, 250, 2)
	if e.Request != 250 {
		t.Errorf("Edt.Request = %d, want 250", e.Request)
	}
	if e.BytesPerSecond != 1000 {
		t.Errorf("Edt.BytesPerSecond = %d, want 1000", e.BytesPerSecond)
	}
	if v := edtInfoFromEdt(e); v.Request != 250 {
		t.Errorf("EdtInfo.Request = %d, want 250", v.Request)
	}
}

// TestNewEdtZeroRequestIsBestEffort 验证未配 request（request=0）的 pod，
// EdtInfo.Request 为 0，等价于现有 best-effort。
func TestNewEdtZeroRequestIsBestEffort(t *testing.T) {
	e := NewEdt(7, 1000, 0, 2)
	if v := edtInfoFromEdt(e); v.Request != 0 {
		t.Errorf("EdtInfo.Request = %d, want 0", v.Request)
	}
}

// TestEdtBinaryValueMapsRequestAndEffBps 验证 Edt（statedb 值）序列化到
// EdtInfo（map value）时，会把 Request 与 EffBps 一并带入，使控制器写回的
// 动态字段能真正落到 BPF map。
func TestEdtBinaryValueMapsRequestAndEffBps(t *testing.T) {
	e := NewEdt(7, 1000, 0, 5)
	e.Request = 300
	e.EffBps = 700

	// 直接断言映射后的 EdtInfo 字段。
	v := edtInfoFromEdt(e)
	if v.Bps != 1000 {
		t.Errorf("Bps = %d, want 1000", v.Bps)
	}
	if v.Request != 300 {
		t.Errorf("Request = %d, want 300", v.Request)
	}
	if v.EffBps != 700 {
		t.Errorf("EffBps = %d, want 700", v.EffBps)
	}
	if v.Prio != 5 {
		t.Errorf("Prio = %d, want 5", v.Prio)
	}
}
