package napi

/*
#include <node/node_api.h>

extern void ExecuteFinalizeCallback(napi_env env, void* finalize_data, void* finalize_hint);
*/
import "C"

import (
	"runtime/cgo"
	"unsafe"
)

type finalizeCallbackData struct {
	fn   Finalize
	hint unsafe.Pointer
}

func prepareFinalize(finalize Finalize, hint unsafe.Pointer) (C.napi_finalize, unsafe.Pointer, cgo.Handle) {
	if finalize == nil {
		return nil, hint, 0
	}
	handle := cgo.NewHandle(&finalizeCallbackData{fn: finalize, hint: hint})
	return C.napi_finalize(C.ExecuteFinalizeCallback), unsafe.Pointer(handle), handle
}

func releaseFinalize(handle cgo.Handle, status Status) {
	if handle != 0 && status != StatusOK {
		handle.Delete()
	}
}

//export ExecuteFinalizeCallback
func ExecuteFinalizeCallback(cEnv C.napi_env, finalizeData, finalizeHint unsafe.Pointer) {
	handle := cgo.Handle(finalizeHint)
	data := handle.Value().(*finalizeCallbackData)
	handle.Delete()
	if data.fn != nil {
		data.fn(Env(cEnv), finalizeData, data.hint)
	}
}
