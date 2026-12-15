package napi

import (
	"testing"
	"unsafe"
)

func TestPrepareFinalizeNil(t *testing.T) {
	hint := unsafe.Pointer(new(int))
	cb, gotHint, handle := prepareFinalize(nil, hint)
	if cb != nil || gotHint != hint || handle != 0 {
		t.Fatalf("nil finalize: cb=%v hint=%v handle=%v", cb, gotHint, handle)
	}
}

func TestExecuteFinalizeCallback(t *testing.T) {
	data := unsafe.Pointer(new(int))
	hint := unsafe.Pointer(new(int))
	var gotData, gotHint unsafe.Pointer
	called := false
	cb, handlePtr, handle := prepareFinalize(func(env Env, finalizeData, finalizeHint unsafe.Pointer) {
		called = true
		gotData = finalizeData
		gotHint = finalizeHint
	}, hint)
	if cb == nil || handle == 0 || handlePtr == hint {
		t.Fatalf("prepare: cb=%v handle=%v ptr=%v", cb, handle, handlePtr)
	}
	ExecuteFinalizeCallback(nil, data, handlePtr)
	if !called || gotData != data || gotHint != hint {
		t.Fatalf("trampoline: called=%v data=%v hint=%v", called, gotData, gotHint)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("handle masih hidup sesudah trampoline")
		}
	}()
	_ = handle.Value()
}

func TestReleaseFinalizeOnFailure(t *testing.T) {
	_, _, handle := prepareFinalize(func(env Env, finalizeData, finalizeHint unsafe.Pointer) {}, nil)
	releaseFinalize(handle, StatusInvalidArg)
	defer func() {
		if recover() == nil {
			t.Fatal("handle masih hidup sesudah release gagal")
		}
	}()
	_ = handle.Value()
}
