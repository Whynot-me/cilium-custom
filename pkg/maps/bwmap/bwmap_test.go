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
